package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openTestDB(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open(%q): %v", dsn, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestCRUDAndReturning(t *testing.T) {
	db := openTestDB(t, ":memory:")
	ctx := context.Background()

	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("PingContext: %v", err)
	}

	_, err := db.ExecContext(ctx, `
		-- multi-statement DDL
		CREATE TABLE items (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			qty INTEGER NOT NULL
		);
		CREATE INDEX idx_items_name ON items(name);
	`)
	if err != nil {
		t.Fatalf("create table: %v", err)
	}

	res, err := db.ExecContext(ctx, `INSERT INTO items (name, qty) VALUES (?, ?)`, "apple", 10)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil || id != 1 {
		t.Fatalf("LastInsertId = %d, %v; want 1, nil", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil || affected != 1 {
		t.Fatalf("RowsAffected = %d, %v; want 1, nil", affected, err)
	}

	var retID int64
	if err := db.QueryRowContext(ctx, `INSERT INTO items (name, qty) VALUES (?1, ?2) RETURNING id`, "banana", 20).Scan(&retID); err != nil {
		t.Fatalf("insert returning: %v", err)
	}
	if retID != 2 {
		t.Fatalf("returning id = %d, want 2", retID)
	}

	res, err = db.ExecContext(ctx, `UPDATE items SET qty = qty + ?1 WHERE name = ?2`, 5, "apple")
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("update RowsAffected = %d, want 1", n)
	}

	var name string
	var qty int64
	if err := db.QueryRowContext(ctx, `SELECT name, qty FROM items WHERE id = ?`, 1).Scan(&name, &qty); err != nil {
		t.Fatalf("select: %v", err)
	}
	if name != "apple" || qty != 15 {
		t.Fatalf("got (%q, %d), want (apple, 15)", name, qty)
	}

	res, err = db.ExecContext(ctx, `DELETE FROM items WHERE id = ?`, 2)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("delete RowsAffected = %d, want 1", n)
	}
}

func TestPreparedStatementsAndNamedParams(t *testing.T) {
	db := openTestDB(t, ":memory:")
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT)`); err != nil {
		t.Fatal(err)
	}

	ins, err := db.PrepareContext(ctx, `INSERT INTO kv (k, v) VALUES (:key, @val)`)
	if err != nil {
		t.Fatalf("prepare insert: %v", err)
	}
	defer ins.Close()

	for i := range 3 {
		if _, err := ins.ExecContext(ctx, sql.Named("key", fmt.Sprintf("k%d", i)), sql.Named("val", fmt.Sprintf("v%d", i))); err != nil {
			t.Fatalf("exec %d: %v", i, err)
		}
	}

	sel, err := db.PrepareContext(ctx, `SELECT v FROM kv WHERE k = $key`)
	if err != nil {
		t.Fatalf("prepare select: %v", err)
	}
	defer sel.Close()

	for i := range 3 {
		var v string
		if err := sel.QueryRowContext(ctx, sql.Named("key", fmt.Sprintf("k%d", i))).Scan(&v); err != nil {
			t.Fatalf("query %d: %v", i, err)
		}
		want := fmt.Sprintf("v%d", i)
		if v != want {
			t.Fatalf("got %q, want %q", v, want)
		}
	}
}

func TestTypesAndNull(t *testing.T) {
	db := openTestDB(t, ":memory:")
	ctx := context.Background()

	_, err := db.ExecContext(ctx, `CREATE TABLE types (
		i INTEGER,
		f REAL,
		s TEXT,
		b BLOB,
		flag INTEGER,
		ts TIMESTAMP
	)`)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 30, 12, 34, 56, 789000000, time.UTC)
	blob := []byte{0x00, 0x01, 0xfe, 0xff}

	if _, err := db.ExecContext(ctx, `INSERT INTO types VALUES (?, ?, ?, ?, ?, ?)`,
		int64(42), 3.14159, "hello", blob, true, now); err != nil {
		t.Fatalf("insert row 1: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO types VALUES (?, ?, ?, ?, ?, ?)`,
		nil, nil, "", []byte{}, false, nil); err != nil {
		t.Fatalf("insert row 2: %v", err)
	}

	rows, err := db.QueryContext(ctx, `SELECT i, f, s, b, flag, ts FROM types`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	// Row 1
	if !rows.Next() {
		t.Fatalf("expected row 1, err=%v", rows.Err())
	}
	var (
		gotI    sql.NullInt64
		gotF    sql.NullFloat64
		gotS    sql.NullString
		gotB    []byte
		gotFlag bool
		gotTS   sql.NullTime
	)
	if err := rows.Scan(&gotI, &gotF, &gotS, &gotB, &gotFlag, &gotTS); err != nil {
		t.Fatalf("scan row 1: %v", err)
	}
	if !gotI.Valid || gotI.Int64 != 42 {
		t.Errorf("int64 = %+v, want 42", gotI)
	}
	if !gotF.Valid || gotF.Float64 != 3.14159 {
		t.Errorf("float64 = %+v, want 3.14159", gotF)
	}
	if !gotS.Valid || gotS.String != "hello" {
		t.Errorf("string = %+v, want hello", gotS)
	}
	if !bytes.Equal(gotB, blob) {
		t.Errorf("blob = %x, want %x", gotB, blob)
	}
	if !gotFlag {
		t.Errorf("bool = false, want true")
	}
	if !gotTS.Valid || !gotTS.Time.Equal(now) {
		t.Errorf("time = %+v, want %v", gotTS, now)
	}

	// Row 2
	if !rows.Next() {
		t.Fatalf("expected row 2, err=%v", rows.Err())
	}
	if err := rows.Scan(&gotI, &gotF, &gotS, &gotB, &gotFlag, &gotTS); err != nil {
		t.Fatalf("scan row 2: %v", err)
	}
	if gotI.Valid || gotF.Valid || gotTS.Valid {
		t.Errorf("expected NULLs, got i=%+v f=%+v ts=%+v", gotI, gotF, gotTS)
	}
	if !gotS.Valid || gotS.String != "" {
		t.Errorf("empty string = %+v, want valid empty string", gotS)
	}
	if gotB == nil || len(gotB) != 0 {
		t.Errorf("empty blob = %#v, want non-nil empty slice", gotB)
	}
	if gotFlag {
		t.Errorf("bool = true, want false")
	}
	if rows.Next() {
		t.Fatal("expected only 2 rows")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
}

func TestTransactionsCommitAndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tx.db")
	db := openTestDB(t, "file:"+path+"?_pragma=journal_mode(WAL)&_txlock=immediate")
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `CREATE TABLE log (msg TEXT)`); err != nil {
		t.Fatal(err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO log VALUES ('committed')`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	tx2, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx 2: %v", err)
	}
	if _, err := tx2.ExecContext(ctx, `INSERT INTO log VALUES ('rolled-back')`); err != nil {
		t.Fatal(err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM log`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
}

func TestPragmasAndErrorCodes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pragmas.db")
	q := url.Values{
		"_pragma": {"journal_mode(WAL)", "foreign_keys(1)", "busy_timeout(2500)", "cache_size(-256)"},
		"_txlock": {"immediate"},
	}
	db := openTestDB(t, "file:"+path+"?"+q.Encode())
	ctx := context.Background()

	var mode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}

	var fk int
	if err := db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Errorf("foreign_keys = %d, want 1", fk)
	}

	var bt int
	if err := db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&bt); err != nil {
		t.Fatal(err)
	}
	if bt != 2500 {
		t.Errorf("busy_timeout = %d, want 2500", bt)
	}

	// Verify extended error code on UNIQUE constraint violation.
	if _, err := db.ExecContext(ctx, `CREATE TABLE u (id INTEGER PRIMARY KEY, email TEXT UNIQUE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO u VALUES (1, 'a@b.c')`); err != nil {
		t.Fatal(err)
	}
	_, err := db.ExecContext(ctx, `INSERT INTO u VALUES (2, 'a@b.c')`)
	if err == nil {
		t.Fatal("expected UNIQUE constraint error")
	}
	var sqlErr *Error
	if !errors.As(err, &sqlErr) {
		t.Fatalf("expected *sqlite.Error, got %T: %v", err, err)
	}
	const sqliteConstraint = 19
	if sqlErr.PrimaryCode() != sqliteConstraint {
		t.Errorf("PrimaryCode = %d, want %d (full code %d)", sqlErr.PrimaryCode(), sqliteConstraint, sqlErr.Code)
	}
}

func TestBusyTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	ctx := context.Background()

	db1 := openTestDB(t, "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(2000)&_txlock=immediate")
	db2 := openTestDB(t, "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(0)&_txlock=immediate")
	db3 := openTestDB(t, "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(2000)&_txlock=immediate")

	if _, err := db1.ExecContext(ctx, `CREATE TABLE t (x INTEGER)`); err != nil {
		t.Fatal(err)
	}

	// Hold an IMMEDIATE write transaction on db1.
	tx, err := db1.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO t VALUES (1)`); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}

	// db2 has busy_timeout=0, so it must fail immediately with SQLITE_BUSY (5).
	_, err = db2.ExecContext(ctx, `INSERT INTO t VALUES (2)`)
	if err == nil {
		_ = tx.Rollback()
		t.Fatal("expected SQLITE_BUSY on db2")
	}
	var sqlErr *Error
	if !errors.As(err, &sqlErr) || sqlErr.PrimaryCode() != 5 {
		_ = tx.Rollback()
		t.Fatalf("expected SQLITE_BUSY (5), got %v", err)
	}

	// db3 has busy_timeout=2000; release tx after 100ms and db3 should succeed.
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = tx.Commit()
	}()
	if _, err := db3.ExecContext(ctx, `INSERT INTO t VALUES (3)`); err != nil {
		t.Fatalf("db3 insert with busy_timeout failed: %v", err)
	}

	var count int
	if err := db1.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("count = %d, want 2", count)
	}
}

func TestContextCancellation(t *testing.T) {
	db := openTestDB(t, ":memory:")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := db.ExecContext(ctx, `SELECT 1`); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT 1`).Scan(new(int)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from QueryRow, got %v", err)
	}
}

func TestConcurrentAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.db")
	db := openTestDB(t, "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate")
	db.SetMaxOpenConns(4)
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `CREATE TABLE counter (id INTEGER PRIMARY KEY AUTOINCREMENT, worker INTEGER)`); err != nil {
		t.Fatal(err)
	}

	const workers = 8
	const perWorker = 25
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range perWorker {
				if _, err := db.ExecContext(ctx, `INSERT INTO counter (worker) VALUES (?)`, id); err != nil {
					errCh <- err
					return
				}
				var n int
				if err := db.QueryRowContext(ctx, `SELECT count(*) FROM counter`).Scan(&n); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent op failed: %v", err)
	}

	var total int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM counter`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != workers*perWorker {
		t.Fatalf("total = %d, want %d", total, workers*perWorker)
	}
}
