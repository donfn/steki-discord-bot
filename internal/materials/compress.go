package materials

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"steki-bot/internal/s3"
)

// An object in the bucket is a header followed by a compressed stream. New
// objects use gzip (STKG\x01); older objects use zstd (STKZ\x01) and are
// decompressed through blastdoor. The header lets a read tell compressed
// objects from older plain ones (only PDFs and JPEGs were ever stored, so the
// magic cannot occur at the start of one), and gives the size and checksum
// that decompression is held to.
const (
	gzipMagic  = "STKG\x01"
	zstdMagic  = "STKZ\x01"
	headerSize = len(gzipMagic) + 8 + sha256.Size

	// wakeAttempts covers the service waking from sleep or restarting after a
	// crash. Its first request after sleeping may get a 502.
	wakeAttempts = 8
	wakeBackoff  = 2 * time.Second
)

type objectFormat uint8

const (
	formatPlain objectFormat = iota
	formatGzip
	formatZstd
)

type objectHeader struct {
	format objectFormat
	size   int64
	sum    [sha256.Size]byte
}

func (h objectHeader) bytes() []byte {
	magic := gzipMagic
	if h.format == formatZstd {
		magic = zstdMagic
	}
	b := append(make([]byte, 0, headerSize), magic...)
	b = binary.BigEndian.AppendUint64(b, uint64(h.size))
	return append(b, h.sum[:]...)
}

func parseHeader(b []byte) (objectHeader, bool) {
	var h objectHeader
	if len(b) < headerSize {
		return h, false
	}
	switch {
	case bytes.HasPrefix(b, []byte(gzipMagic)):
		h.format = formatGzip
	case bytes.HasPrefix(b, []byte(zstdMagic)):
		h.format = formatZstd
	default:
		return h, false
	}
	h.size = int64(binary.BigEndian.Uint64(b[len(gzipMagic):]))
	copy(h.sum[:], b[len(gzipMagic)+8:])
	return h, h.size >= 0
}

// ready waits for the service to answer, so that a stream which cannot be
// replayed is only sent once it is awake.
func (c *Converter) ready(ctx context.Context) error {
	if c == nil || c.url == "/convert" {
		return errors.New("materials: BLASTDOOR_URL is not set")
	}
	var last error
	for attempt := range wakeAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wakeBackoff):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base("/healthz"), nil)
		if err != nil {
			return err
		}
		resp, err := c.stream.Do(req)
		if err != nil {
			last = err
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusNoContent {
			return nil
		}
		last = fmt.Errorf("materials: blastdoor answered %d", resp.StatusCode)
	}
	return fmt.Errorf("materials: blastdoor is not answering: %w", last)
}

func (c *Converter) base(path string) string { return strings.TrimSuffix(c.url, "/convert") + path }

// post starts a stream through the service. The caller closes the reply.
func (c *Converter) post(ctx context.Context, path string, body io.Reader) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base(path), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.stream.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("materials: blastdoor answered %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func discard(f *os.File) {
	f.Close()
	os.Remove(f.Name())
}

// compressGzip compresses r into a temporary file on disk, verifies the
// compressed stream decodes back to the exact input size and SHA-256 checksum,
// and returns the rewound file, its compressed size, and the STKG\x01 header.
func compressGzip(r io.Reader, wantSize int64) (*os.File, int64, objectHeader, error) {
	out, err := os.CreateTemp("", "steki-gzip-")
	if err != nil {
		return nil, 0, objectHeader{}, fmt.Errorf("compress: %w", err)
	}
	h := sha256.New()
	gz := gzip.NewWriter(out)
	n, err := io.Copy(io.MultiWriter(gz, h), r)
	if err != nil {
		_ = gz.Close()
		discard(out)
		return nil, 0, objectHeader{}, fmt.Errorf("read: %w", err)
	}
	if wantSize >= 0 && n != wantSize {
		_ = gz.Close()
		discard(out)
		return nil, 0, objectHeader{}, fmt.Errorf("read: got %d of %d bytes", n, wantSize)
	}
	if err := gz.Close(); err != nil {
		discard(out)
		return nil, 0, objectHeader{}, fmt.Errorf("compress: %w", err)
	}
	info, err := out.Stat()
	if err != nil {
		discard(out)
		return nil, 0, objectHeader{}, fmt.Errorf("compress: %w", err)
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	hdr := objectHeader{format: formatGzip, size: n, sum: sum}
	if err := verifyGzip(out, hdr); err != nil {
		discard(out)
		return nil, 0, objectHeader{}, fmt.Errorf("compress: %w", err)
	}
	return out, info.Size(), hdr, nil
}

func verifyGzip(f *os.File, hdr objectHeader) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	gr, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("materials: compressed data does not decode: %w", err)
	}
	defer gr.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(gr, hdr.size+1))
	if err != nil {
		return fmt.Errorf("materials: compressed data does not decode: %w", err)
	}
	if err := gr.Close(); err != nil {
		return fmt.Errorf("materials: compressed data does not decode: %w", err)
	}
	if n != hdr.size || !bytes.Equal(h.Sum(nil), hdr.sum[:]) {
		return errors.New("materials: compressed data does not match the file")
	}
	_, err = f.Seek(0, io.SeekStart)
	return err
}

// Store compresses size bytes from r into the object at key.
func (b *Bucket) Store(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	out, gn, hdr, err := compressGzip(r, size)
	if err != nil {
		return err
	}
	defer discard(out)
	b.writes.Lock()
	defer b.writes.Unlock()
	return b.put(ctx, MaterialPrefix+key, io.MultiReader(bytes.NewReader(hdr.bytes()), out), int64(headerSize)+gn, contentType)
}

// Fetch writes the object at key to w as stored, and reports whether it exists.
// It and PutFile are for the members' notes, which live outside MaterialPrefix.
func (b *Bucket) Fetch(ctx context.Context, key string, w io.Writer) (bool, error) {
	if _, err := b.client.Get(ctx, key, w); err != nil {
		if errors.Is(err, s3.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// PutFile uploads the file at path to key as it is.
func (b *Bucket) PutFile(ctx context.Context, key, path, contentType string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	b.writes.Lock()
	defer b.writes.Unlock()
	return b.put(ctx, key, f, info.Size(), contentType)
}

// Open returns the file at key, decompressed as it is read, and its original
// size. The caller closes it. Plain objects from before compression are read
// as they are.
func (b *Bucket) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	obj, _, size, err := b.client.Open(ctx, MaterialPrefix+key)
	if err != nil {
		return nil, 0, err
	}
	head := make([]byte, headerSize)
	n, err := io.ReadFull(obj, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		_ = obj.Close()
		return nil, 0, err
	}
	head = head[:n]
	hdr, packed := parseHeader(head)
	if !packed {
		return &plainObject{Reader: io.MultiReader(bytes.NewReader(head), obj), obj: obj}, size, nil
	}
	var r io.ReadCloser
	switch hdr.format {
	case formatGzip:
		r, err = decompressGzip(obj, hdr)
	case formatZstd:
		r, err = b.codec.decompress(ctx, obj, hdr)
	default:
		_ = obj.Close()
		return nil, 0, fmt.Errorf("materials: unsupported object format %d", hdr.format)
	}
	if err != nil {
		_ = obj.Close()
		return nil, 0, err
	}
	return r, hdr.size, nil
}

func decompressGzip(src io.ReadCloser, hdr objectHeader) (io.ReadCloser, error) {
	gr, err := gzip.NewReader(src)
	if err != nil {
		return nil, fmt.Errorf("materials: gzip header: %w", err)
	}
	return &checkedReader{
		src:     gr,
		left:    hdr.size,
		want:    hdr.sum,
		h:       sha256.New(),
		closers: []io.Closer{gr, src},
		cancel:  func() {},
	}, nil
}

type plainObject struct {
	io.Reader
	obj io.Closer
}

func (p *plainObject) Close() error { return p.obj.Close() }

// decompress streams src through the service. Closing the result ends the
// stream and closes src.
func (c *Converter) decompress(ctx context.Context, src io.ReadCloser, hdr objectHeader) (io.ReadCloser, error) {
	if err := c.ready(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	body, err := c.post(ctx, "/decompress", src)
	if err != nil {
		cancel()
		return nil, err
	}
	return &checkedReader{src: body, left: hdr.size, want: hdr.sum, h: sha256.New(), closers: []io.Closer{body, src}, cancel: cancel}, nil
}

// checkedReader holds the service's output to the header's size and checksum.
// The last byte is only handed over once the checksum matched, so a tampered
// file ends as an error, one byte short, and a client sees an interrupted
// download rather than a complete file.
type checkedReader struct {
	src     io.Reader
	left    int64
	want    [sha256.Size]byte
	h       hash.Hash
	checked bool
	closers []io.Closer
	cancel  context.CancelFunc
}

var errBadStream = errors.New("materials: decompressed file does not match its checksum")

func (r *checkedReader) Read(p []byte) (int, error) {
	if r.left == 0 && r.checked {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.left > 1 {
		if int64(len(p)) > r.left-1 {
			p = p[:r.left-1]
		}
		n, err := r.src.Read(p)
		r.h.Write(p[:n])
		r.left -= int64(n)
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return n, err
	}
	// Whatever follows the last byte means the stream is longer than promised.
	var last [2]byte
	n, err := io.ReadFull(r.src, last[:])
	if !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		if err == nil {
			err = errBadStream
		}
		return 0, err
	}
	if int64(n) != r.left {
		return 0, errBadStream
	}
	r.h.Write(last[:n])
	if !bytes.Equal(r.h.Sum(nil), r.want[:]) {
		return 0, errBadStream
	}
	r.checked = true
	r.left = 0
	if n == 0 {
		return 0, io.EOF
	}
	p[0] = last[0]
	return 1, nil
}

func (r *checkedReader) Close() error {
	r.cancel()
	for _, c := range r.closers {
		_ = c.Close()
	}
	return nil
}
