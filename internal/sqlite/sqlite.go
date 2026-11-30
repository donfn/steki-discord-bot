// Package sqlite provides a minimal Cgo database/sql/driver backed by system libsqlite3.
package sqlite

/*
#cgo LDFLAGS: -lsqlite3
#include <sqlite3.h>
#include <stdlib.h>

static const char go_sqlite_empty[1] = {0};

static int go_sqlite3_prepare_v2(sqlite3 *db, const char *sql, int sql_len, sqlite3_stmt **stmt, int *consumed) {
	const char *tail = NULL;
	int rc = sqlite3_prepare_v2(db, sql, sql_len, stmt, &tail);
	if (rc == SQLITE_OK && tail != NULL) {
		*consumed = (int)(tail - sql);
	} else {
		*consumed = sql_len;
	}
	return rc;
}

static int go_sqlite3_bind_text(sqlite3_stmt *stmt, int idx, const char *val, int len) {
	if (len == 0) {
		return sqlite3_bind_text(stmt, idx, go_sqlite_empty, 0, SQLITE_STATIC);
	}
	return sqlite3_bind_text(stmt, idx, val, len, SQLITE_TRANSIENT);
}

static int go_sqlite3_bind_blob(sqlite3_stmt *stmt, int idx, const void *val, int len) {
	if (len == 0) {
		return sqlite3_bind_blob(stmt, idx, go_sqlite_empty, 0, SQLITE_STATIC);
	}
	return sqlite3_bind_blob(stmt, idx, val, len, SQLITE_TRANSIENT);
}

static void go_sqlite3_disable_persist_wal(sqlite3 *db) {
	int zero = 0;
	sqlite3_file_control(db, "main", SQLITE_FCNTL_PERSIST_WAL, &zero);
}
*/
import "C"

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"
)

func init() {
	sql.Register("sqlite", &Driver{})
}

// Error represents a SQLite error with its extended result code and message.
type Error struct {
	Code int
	Msg  string
}

func (e *Error) Error() string {
	return fmt.Sprintf("sqlite: %s (code %d)", e.Msg, e.Code)
}

// PrimaryCode returns the primary (low 8-bit) SQLite result code.
func (e *Error) PrimaryCode() int {
	return e.Code & 0xff
}

func sqliteError(db *C.sqlite3, rc C.int) error {
	code := int(rc)
	var msg string
	if db != nil {
		if ext := int(C.sqlite3_extended_errcode(db)); ext != 0 && (ext&0xff) == (code&0xff) {
			code = ext
		}
		if cmsg := C.sqlite3_errmsg(db); cmsg != nil {
			msg = C.GoString(cmsg)
		}
	}
	if msg == "" {
		msg = C.GoString(C.sqlite3_errstr(rc))
	}
	return &Error{Code: code, Msg: msg}
}

// Driver implements database/sql/driver.Driver for SQLite via libsqlite3.
type Driver struct{}

type dsnConfig struct {
	filename    string
	flags       C.int
	pragmas     []string
	txLock      string
	busyTimeout int
}

func parseDSN(dsn string) (dsnConfig, error) {
	cfg := dsnConfig{
		filename: dsn,
		flags:    C.SQLITE_OPEN_READWRITE | C.SQLITE_OPEN_CREATE,
		txLock:   "deferred",
	}

	rawPath := dsn
	var rawQuery string
	if idx := strings.IndexByte(dsn, '?'); idx >= 0 {
		rawPath = dsn[:idx]
		rawQuery = dsn[idx+1:]
	}

	isURI := strings.HasPrefix(rawPath, "file:")
	if isURI {
		cfg.flags |= C.SQLITE_OPEN_URI
	}

	if rawQuery != "" {
		q, err := url.ParseQuery(rawQuery)
		if err != nil {
			return cfg, fmt.Errorf("sqlite: parse dsn query: %w", err)
		}
		if pragmas, ok := q["_pragma"]; ok {
			cfg.pragmas = pragmas
			delete(q, "_pragma")
		}
		if txlock := q.Get("_txlock"); txlock != "" {
			switch strings.ToLower(txlock) {
			case "deferred", "immediate", "exclusive":
				cfg.txLock = strings.ToLower(txlock)
			default:
				return cfg, fmt.Errorf("sqlite: invalid _txlock %q", txlock)
			}
			delete(q, "_txlock")
		}
		if bt := q.Get("_busy_timeout"); bt != "" {
			ms, err := strconv.Atoi(bt)
			if err != nil || ms < 0 {
				return cfg, fmt.Errorf("sqlite: invalid _busy_timeout %q", bt)
			}
			cfg.busyTimeout = ms
			delete(q, "_busy_timeout")
		}

		if isURI && len(q) > 0 {
			cfg.filename = rawPath + "?" + q.Encode()
		} else {
			cfg.filename = rawPath
		}
	}

	return cfg, nil
}

// Open opens a new SQLite database connection.
func (d *Driver) Open(dsn string) (driver.Conn, error) {
	cfg, err := parseDSN(dsn)
	if err != nil {
		return nil, err
	}

	cpath := C.CString(cfg.filename)
	defer C.free(unsafe.Pointer(cpath))

	var db *C.sqlite3
	rc := C.sqlite3_open_v2(cpath, &db, cfg.flags, nil)
	if rc != C.SQLITE_OK {
		err := sqliteError(db, rc)
		if db != nil {
			C.sqlite3_close_v2(db)
		}
		return nil, err
	}

	C.sqlite3_extended_result_codes(db, 1)
	C.go_sqlite3_disable_persist_wal(db)
	if cfg.busyTimeout > 0 {
		C.sqlite3_busy_timeout(db, C.int(cfg.busyTimeout))
	}

	c := &conn{
		db:     db,
		txLock: cfg.txLock,
	}

	for _, p := range cfg.pragmas {
		if _, err := c.execLocked("PRAGMA "+p, nil); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("sqlite: pragma %s: %w", p, err)
		}
	}

	return c, nil
}

type conn struct {
	mu     sync.Mutex
	db     *C.sqlite3
	txLock string
	closed bool
}

var (
	_ driver.Conn               = (*conn)(nil)
	_ driver.ConnPrepareContext = (*conn)(nil)
	_ driver.ConnBeginTx        = (*conn)(nil)
	_ driver.ExecerContext      = (*conn)(nil)
	_ driver.QueryerContext     = (*conn)(nil)
	_ driver.Pinger             = (*conn)(nil)
	_ driver.SessionResetter    = (*conn)(nil)
	_ driver.Validator          = (*conn)(nil)
)

// watchContext interrupts SQLite if ctx is canceled while an operation runs.
// The returned stop function waits for the watcher goroutine to exit before returning,
// ensuring sqlite3_interrupt is never called after the operation or Close.
func (c *conn) watchContext(ctx context.Context) func() {
	if ctx == nil || ctx.Done() == nil {
		return func() {}
	}
	done := make(chan struct{})
	exited := make(chan struct{})
	db := c.db
	go func() {
		defer close(exited)
		select {
		case <-ctx.Done():
			C.sqlite3_interrupt(db)
		case <-done:
		}
	}()
	return func() {
		close(done)
		<-exited
	}
}

func (c *conn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	if c.db == nil {
		return nil
	}
	rc := C.sqlite3_close_v2(c.db)
	c.db = nil
	if rc != C.SQLITE_OK {
		return sqliteError(nil, rc)
	}
	return nil
}

func (c *conn) IsValid() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && c.db != nil
}

func (c *conn) ResetSession(_ context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.db == nil {
		return driver.ErrBadConn
	}
	return nil
}

func (c *conn) Ping(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.db == nil {
		return driver.ErrBadConn
	}
	stop := c.watchContext(ctx)
	defer stop()
	_, err := c.execLocked("SELECT 1", nil)
	if err != nil && ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (c *conn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.db == nil {
		return nil, driver.ErrBadConn
	}

	stop := c.watchContext(ctx)
	defer stop()

	st, err := c.prepareSingleLocked(query)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return &stmt{c: c, stmt: st}, nil
}

func (c *conn) prepareSingleLocked(query string) (*C.sqlite3_stmt, error) {
	rem := query
	for len(rem) > 0 {
		var st *C.sqlite3_stmt
		var consumed C.int
		csql := (*C.char)(unsafe.Pointer(unsafe.StringData(rem)))
		rc := C.go_sqlite3_prepare_v2(c.db, csql, C.int(len(rem)), &st, &consumed)
		if rc != C.SQLITE_OK {
			return nil, sqliteError(c.db, rc)
		}
		if st != nil {
			return st, nil
		}
		if consumed <= 0 {
			break
		}
		rem = rem[consumed:]
	}
	return nil, errors.New("sqlite: empty query")
}

func (c *conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	iso := sql.IsolationLevel(opts.Isolation)
	if iso != sql.LevelDefault && iso != sql.LevelSerializable {
		return nil, fmt.Errorf("sqlite: unsupported isolation level %v", iso)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.db == nil {
		return nil, driver.ErrBadConn
	}

	beginSQL := "BEGIN DEFERRED"
	if !opts.ReadOnly {
		switch c.txLock {
		case "immediate":
			beginSQL = "BEGIN IMMEDIATE"
		case "exclusive":
			beginSQL = "BEGIN EXCLUSIVE"
		}
	}

	stop := c.watchContext(ctx)
	defer stop()

	if _, err := c.execLocked(beginSQL, nil); err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return &tx{c: c}, nil
}

func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.db == nil {
		return nil, driver.ErrBadConn
	}

	stop := c.watchContext(ctx)
	defer stop()

	res, err := c.execLocked(query, args)
	if err != nil && ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return res, err
}

func (c *conn) execLocked(query string, args []driver.NamedValue) (driver.Result, error) {
	rem := query
	var executed bool
	for len(rem) > 0 {
		var st *C.sqlite3_stmt
		var consumed C.int
		csql := (*C.char)(unsafe.Pointer(unsafe.StringData(rem)))
		rc := C.go_sqlite3_prepare_v2(c.db, csql, C.int(len(rem)), &st, &consumed)
		if rc != C.SQLITE_OK {
			return nil, sqliteError(c.db, rc)
		}
		if st != nil {
			if len(args) > 0 {
				if err := bindValues(c.db, st, args); err != nil {
					C.sqlite3_finalize(st)
					return nil, err
				}
			}
			for {
				rc = C.sqlite3_step(st)
				if rc == C.SQLITE_ROW {
					continue
				}
				break
			}
			if rc != C.SQLITE_DONE {
				err := sqliteError(c.db, rc)
				C.sqlite3_finalize(st)
				return nil, err
			}
			if frc := C.sqlite3_finalize(st); frc != C.SQLITE_OK {
				return nil, sqliteError(c.db, frc)
			}
			executed = true
		}
		if consumed <= 0 {
			break
		}
		rem = rem[consumed:]
	}
	if !executed {
		return result{}, nil
	}
	return result{
		lastInsertID: int64(C.sqlite3_last_insert_rowid(c.db)),
		rowsAffected: int64(C.sqlite3_changes(c.db)),
	}, nil
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.db == nil {
		return nil, driver.ErrBadConn
	}

	stop := c.watchContext(ctx)
	defer stop()

	st, err := c.prepareSingleLocked(query)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if len(args) > 0 {
		if err := bindValues(c.db, st, args); err != nil {
			C.sqlite3_finalize(st)
			return nil, err
		}
	}
	return newRows(c, st, true, ctx), nil
}

type tx struct {
	c *conn
}

func (t *tx) Commit() error {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	if t.c.closed || t.c.db == nil {
		return driver.ErrBadConn
	}
	_, err := t.c.execLocked("COMMIT", nil)
	return err
}

func (t *tx) Rollback() error {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	if t.c.closed || t.c.db == nil {
		return driver.ErrBadConn
	}
	_, err := t.c.execLocked("ROLLBACK", nil)
	return err
}

type stmt struct {
	c      *conn
	stmt   *C.sqlite3_stmt
	closed bool
}

var (
	_ driver.Stmt             = (*stmt)(nil)
	_ driver.StmtExecContext  = (*stmt)(nil)
	_ driver.StmtQueryContext = (*stmt)(nil)
)

func (s *stmt) Close() error {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.stmt == nil {
		return nil
	}
	rc := C.sqlite3_finalize(s.stmt)
	s.stmt = nil
	if rc != C.SQLITE_OK && s.c.db != nil {
		return sqliteError(s.c.db, rc)
	}
	return nil
}

func (s *stmt) NumInput() int {
	return -1
}

func (s *stmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), valuesToNamed(args))
}

func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if s.closed || s.stmt == nil || s.c.closed || s.c.db == nil {
		return nil, driver.ErrBadConn
	}

	stop := s.c.watchContext(ctx)
	defer stop()

	C.sqlite3_reset(s.stmt)
	C.sqlite3_clear_bindings(s.stmt)
	if len(args) > 0 {
		if err := bindValues(s.c.db, s.stmt, args); err != nil {
			return nil, err
		}
	}

	var rc C.int
	for {
		rc = C.sqlite3_step(s.stmt)
		if rc == C.SQLITE_ROW {
			continue
		}
		break
	}
	if rc != C.SQLITE_DONE {
		err := sqliteError(s.c.db, rc)
		C.sqlite3_reset(s.stmt)
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	C.sqlite3_reset(s.stmt)
	return result{
		lastInsertID: int64(C.sqlite3_last_insert_rowid(s.c.db)),
		rowsAffected: int64(C.sqlite3_changes(s.c.db)),
	}, nil
}

func (s *stmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamed(args))
}

func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if s.closed || s.stmt == nil || s.c.closed || s.c.db == nil {
		return nil, driver.ErrBadConn
	}

	C.sqlite3_reset(s.stmt)
	C.sqlite3_clear_bindings(s.stmt)
	if len(args) > 0 {
		if err := bindValues(s.c.db, s.stmt, args); err != nil {
			return nil, err
		}
	}
	return newRows(s.c, s.stmt, false, ctx), nil
}

type rows struct {
	c        *conn
	stmt     *C.sqlite3_stmt
	ctx      context.Context
	owned    bool
	closed   bool
	cols     []string
	declType []string
}

func newRows(c *conn, st *C.sqlite3_stmt, owned bool, ctx context.Context) *rows {
	n := int(C.sqlite3_column_count(st))
	cols := make([]string, n)
	decl := make([]string, n)
	for i := range n {
		if name := C.sqlite3_column_name(st, C.int(i)); name != nil {
			cols[i] = C.GoString(name)
		}
		if dt := C.sqlite3_column_decltype(st, C.int(i)); dt != nil {
			decl[i] = strings.ToUpper(C.GoString(dt))
		}
	}
	return &rows{
		c:        c,
		stmt:     st,
		ctx:      ctx,
		owned:    owned,
		cols:     cols,
		declType: decl,
	}
}

func (r *rows) Columns() []string {
	return r.cols
}

func (r *rows) Close() error {
	r.c.mu.Lock()
	defer r.c.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	if r.stmt == nil {
		return nil
	}
	if r.owned {
		rc := C.sqlite3_finalize(r.stmt)
		r.stmt = nil
		if rc != C.SQLITE_OK && r.c.db != nil {
			return sqliteError(r.c.db, rc)
		}
		return nil
	}
	rc := C.sqlite3_reset(r.stmt)
	C.sqlite3_clear_bindings(r.stmt)
	r.stmt = nil
	if rc != C.SQLITE_OK && r.c.db != nil {
		return sqliteError(r.c.db, rc)
	}
	return nil
}

func (r *rows) Next(dest []driver.Value) error {
	if r.ctx != nil {
		if err := r.ctx.Err(); err != nil {
			return err
		}
	}
	r.c.mu.Lock()
	defer r.c.mu.Unlock()
	if r.closed || r.stmt == nil {
		return io.EOF
	}
	stop := r.c.watchContext(r.ctx)
	rc := C.sqlite3_step(r.stmt)
	stop()
	if rc == C.SQLITE_DONE {
		return io.EOF
	}
	if rc != C.SQLITE_ROW {
		if r.ctx != nil && r.ctx.Err() != nil {
			return r.ctx.Err()
		}
		return sqliteError(r.c.db, rc)
	}
	for i := range dest {
		ci := C.int(i)
		switch C.sqlite3_column_type(r.stmt, ci) {
		case C.SQLITE_NULL:
			dest[i] = nil
		case C.SQLITE_INTEGER:
			dest[i] = int64(C.sqlite3_column_int64(r.stmt, ci))
		case C.SQLITE_FLOAT:
			dest[i] = float64(C.sqlite3_column_double(r.stmt, ci))
		case C.SQLITE_TEXT:
			n := C.sqlite3_column_bytes(r.stmt, ci)
			var s string
			if n > 0 {
				ptr := C.sqlite3_column_text(r.stmt, ci)
				s = C.GoStringN((*C.char)(unsafe.Pointer(ptr)), n)
			}
			if i < len(r.declType) && isTimeDeclType(r.declType[i]) {
				if t, ok := parseSQLiteTime(s); ok {
					dest[i] = t
					continue
				}
			}
			dest[i] = s
		case C.SQLITE_BLOB:
			n := C.sqlite3_column_bytes(r.stmt, ci)
			if n == 0 {
				dest[i] = []byte{}
			} else {
				ptr := C.sqlite3_column_blob(r.stmt, ci)
				dest[i] = C.GoBytes(ptr, n)
			}
		default:
			dest[i] = nil
		}
	}
	return nil
}

func isTimeDeclType(dt string) bool {
	switch dt {
	case "DATETIME", "TIMESTAMP", "DATE", "TIME":
		return true
	}
	return false
}

var timeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05-07:00",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

func parseSQLiteTime(s string) (time.Time, bool) {
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

type result struct {
	lastInsertID int64
	rowsAffected int64
}

func (r result) LastInsertId() (int64, error) { return r.lastInsertID, nil }
func (r result) RowsAffected() (int64, error) { return r.rowsAffected, nil }

func valuesToNamed(args []driver.Value) []driver.NamedValue {
	if len(args) == 0 {
		return nil
	}
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

func bindValues(db *C.sqlite3, st *C.sqlite3_stmt, args []driver.NamedValue) error {
	for _, arg := range args {
		idx := C.int(arg.Ordinal)
		if arg.Name != "" {
			idx = findNamedParam(st, arg.Name)
			if idx == 0 {
				return fmt.Errorf("sqlite: named parameter %q not found", arg.Name)
			}
		}
		if err := bindValue(db, st, idx, arg.Value); err != nil {
			return err
		}
	}
	return nil
}

func findNamedParam(st *C.sqlite3_stmt, name string) C.int {
	for _, prefix := range []string{":", "@", "$"} {
		cname := C.CString(prefix + name)
		idx := C.sqlite3_bind_parameter_index(st, cname)
		C.free(unsafe.Pointer(cname))
		if idx > 0 {
			return idx
		}
	}
	return 0
}

func bindValue(db *C.sqlite3, st *C.sqlite3_stmt, idx C.int, val driver.Value) error {
	var rc C.int
	switch v := val.(type) {
	case nil:
		rc = C.sqlite3_bind_null(st, idx)
	case int64:
		rc = C.sqlite3_bind_int64(st, idx, C.sqlite3_int64(v))
	case float64:
		rc = C.sqlite3_bind_double(st, idx, C.double(v))
	case bool:
		if v {
			rc = C.sqlite3_bind_int64(st, idx, 1)
		} else {
			rc = C.sqlite3_bind_int64(st, idx, 0)
		}
	case string:
		var ptr *C.char
		if len(v) > 0 {
			ptr = (*C.char)(unsafe.Pointer(unsafe.StringData(v)))
		}
		rc = C.go_sqlite3_bind_text(st, idx, ptr, C.int(len(v)))
	case []byte:
		if v == nil {
			rc = C.sqlite3_bind_null(st, idx)
		} else {
			var ptr unsafe.Pointer
			if len(v) > 0 {
				ptr = unsafe.Pointer(&v[0])
			}
			rc = C.go_sqlite3_bind_blob(st, idx, ptr, C.int(len(v)))
		}
	case time.Time:
		s := v.UTC().Format(time.RFC3339Nano)
		ptr := (*C.char)(unsafe.Pointer(unsafe.StringData(s)))
		rc = C.go_sqlite3_bind_text(st, idx, ptr, C.int(len(s)))
	default:
		return fmt.Errorf("sqlite: unsupported parameter type %T", val)
	}
	if rc != C.SQLITE_OK {
		return sqliteError(db, rc)
	}
	return nil
}
