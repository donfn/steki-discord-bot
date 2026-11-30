package materials

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"steki-bot/blastdoor"
	"steki-bot/internal/s3"
)

func header(data []byte) objectHeader {
	return objectHeader{format: formatGzip, size: int64(len(data)), sum: sha256.Sum256(data)}
}

func TestHeaderRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format objectFormat
		magic  string
	}{
		{"gzip", formatGzip, gzipMagic},
		{"zstd", formatZstd, zstdMagic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := objectHeader{format: tc.format, size: 5, sum: sha256.Sum256([]byte("hello"))}
			raw := h.bytes()
			if !bytes.HasPrefix(raw, []byte(tc.magic)) {
				t.Fatalf("magic = %q, want prefix %q", raw[:5], tc.magic)
			}
			got, ok := parseHeader(raw)
			if !ok || got != h {
				t.Fatalf("%+v %v", got, ok)
			}
		})
	}
	for _, plain := range []string{"%PDF-1.7 and plenty more bytes after the magic, enough for a header", "\xff\xd8\xff", "", "STKX\x01" + strings.Repeat("a", headerSize)} {
		if _, ok := parseHeader([]byte(plain)); ok {
			t.Errorf("%q taken for compressed", plain)
		}
	}
}

func checked(stream, promised []byte) *checkedReader {
	h := header(promised)
	return &checkedReader{src: bytes.NewReader(stream), left: h.size, want: h.sum, h: sha256.New(), cancel: func() {}}
}

func TestCheckedReader(t *testing.T) {
	file := []byte("the real file")
	for name, c := range map[string]struct {
		stream, promised []byte
		ok               bool
	}{
		"good":      {file, file, true},
		"one byte":  {[]byte("x"), []byte("x"), true},
		"empty":     {nil, nil, true},
		"tampered":  {[]byte("the fake file"), file, false},
		"short":     {file[:5], file, false},
		"long":      {append(bytes.Clone(file), 'x'), file, false},
		"from none": {[]byte("x"), nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := io.ReadAll(iotestSmall{checked(c.stream, c.promised)})
			if c.ok {
				if err != nil || !bytes.Equal(got, c.promised) {
					t.Fatalf("%q %v", got, err)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted")
			}
			// A client must never receive the complete length of a bad file.
			if len(c.promised) > 0 && len(got) >= len(c.promised) {
				t.Errorf("handed over %d of %d bytes", len(got), len(c.promised))
			}
		})
	}
}

// iotestSmall reads through a small buffer, to cross the last-byte boundary in
// several steps.
type iotestSmall struct{ r io.Reader }

func (s iotestSmall) Read(p []byte) (int, error) {
	if len(p) > 3 {
		p = p[:3]
	}
	return s.r.Read(p)
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCompressGzipRoundTrip(t *testing.T) {
	cases := map[string][]byte{
		"empty":    {},
		"one byte": []byte("x"),
		"small":    []byte("hello course material"),
		"large":    []byte(strings.Repeat("%PDF course material 0123456789\n", 2000)),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			out, gn, hdr, err := compressGzip(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatal(err)
			}
			defer discard(out)
			if hdr.format != formatGzip || hdr.size != int64(len(data)) || hdr.sum != sha256.Sum256(data) {
				t.Fatalf("unexpected header: %+v", hdr)
			}
			if len(data) > 1024 && gn >= int64(len(data))/10 {
				t.Errorf("compressed %d to %d bytes", len(data), gn)
			}
			raw := hdr.bytes()
			if !bytes.HasPrefix(raw, []byte(gzipMagic)) {
				t.Fatalf("header magic = %q, want %q", raw[:5], gzipMagic)
			}
			parsed, ok := parseHeader(raw)
			if !ok || parsed != hdr {
				t.Fatalf("parseHeader = %+v %v", parsed, ok)
			}
			r, err := decompressGzip(io.NopCloser(out), parsed)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got, err := io.ReadAll(iotestSmall{r})
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("decoded %d bytes, err=%v", len(got), err)
			}
		})
	}

	if _, _, _, err := compressGzip(bytes.NewReader([]byte("abc")), 5); err == nil {
		t.Fatal("accepted mismatched input size")
	}
}

func TestVerifyGzipRejectsBadData(t *testing.T) {
	file := []byte(strings.Repeat("course material ", 100))
	hdr := header(file)
	for name, c := range map[string]struct {
		payload []byte
		ok      bool
	}{
		"good":       {gzipBytes(t, file), true},
		"other file": {gzipBytes(t, []byte("something else entirely")), false},
		"garbage":    {[]byte("not gzip at all"), false},
	} {
		t.Run(name, func(t *testing.T) {
			f, err := os.CreateTemp("", "steki-gzip-test-")
			if err != nil {
				t.Fatal(err)
			}
			defer discard(f)
			if _, err := f.Write(c.payload); err != nil {
				t.Fatal(err)
			}
			err = verifyGzip(f, hdr)
			if (err == nil) != c.ok {
				t.Fatalf("verifyGzip err = %v, want ok=%v", err, c.ok)
			}
		})
	}
}

func TestLegacyZstdDecompress(t *testing.T) {
	file := []byte(strings.Repeat("legacy zstd course material ", 100))
	hdr := objectHeader{format: formatZstd, size: int64(len(file)), sum: sha256.Sum256(file)}
	raw := hdr.bytes()
	parsed, ok := parseHeader(raw)
	if !ok || parsed.format != formatZstd || parsed != hdr {
		t.Fatalf("parseHeader(STKZ) = %+v %v", parsed, ok)
	}

	for name, c := range map[string]struct {
		reply []byte
		ok    bool
	}{
		"good":     {file, true},
		"tampered": {bytes.Replace(bytes.Clone(file), []byte("legacy"), []byte("forged"), 1), false},
		"short":    {file[:len(file)/2], false},
	} {
		t.Run(name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/healthz":
					w.WriteHeader(http.StatusNoContent)
				case "/decompress":
					io.Copy(io.Discard, r.Body)
					w.Write(c.reply)
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()
			r, err := NewConverter(ts.URL).decompress(context.Background(), io.NopCloser(bytes.NewReader([]byte("zstd-bytes"))), parsed)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got, err := io.ReadAll(iotestSmall{r})
			if c.ok {
				if err != nil || !bytes.Equal(got, file) {
					t.Fatalf("got %d bytes, err=%v", len(got), err)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted bad legacy zstd reply")
			}
			if len(got) >= len(file) {
				t.Errorf("handed over %d of %d bytes", len(got), len(file))
			}
		})
	}

	t.Run("blastdoor-cli", func(t *testing.T) {
		if _, err := exec.LookPath("zstd"); err != nil {
			t.Skip("zstd not installed")
		}
		cmd := exec.Command("zstd", "-q", "-c")
		cmd.Stdin = bytes.NewReader(file)
		zstdPayload, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(blastdoor.Handler(slog.New(slog.NewTextHandler(io.Discard, nil))))
		defer ts.Close()
		r, err := NewConverter(ts.URL).decompress(context.Background(), io.NopCloser(bytes.NewReader(zstdPayload)), parsed)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		got, err := io.ReadAll(r)
		if err != nil || !bytes.Equal(got, file) {
			t.Fatalf("blastdoor zstd decompress: got %d bytes, err=%v", len(got), err)
		}
	})
}

// TestBucketEndToEnd runs the real service against a real S3 server. Point
// STEKI_TEST_S3 at a MinIO (minioadmin credentials).
func TestBucketEndToEnd(t *testing.T) {
	host := os.Getenv("STEKI_TEST_S3")
	if host == "" {
		t.Skip("STEKI_TEST_S3 not set")
	}
	ctx := context.Background()
	ts := httptest.NewServer(blastdoor.Handler(slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer ts.Close()
	endpoint := host
	if !strings.Contains(endpoint, "://") {
		endpoint = "http://" + endpoint
	}
	const name = "steki-test"
	client, err := s3.New(s3.Config{
		Endpoint:  endpoint,
		AccessKey: "minioadmin",
		SecretKey: "minioadmin",
		Bucket:    name,
		PathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := client.BucketExists(ctx); !ok {
		if err := client.CreateBucket(ctx); err != nil {
			t.Fatal(err)
		}
	}
	b := &Bucket{client: client, name: name, codec: NewConverter(ts.URL)}
	file := []byte(strings.Repeat("%PDF course material 0123456789\n", 20000))

	read := func(key string, want []byte) {
		t.Helper()
		r, size, err := b.Open(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		got, err := io.ReadAll(r)
		if err != nil || !bytes.Equal(got, want) || size != int64(len(want)) {
			t.Fatalf("read %s: %d bytes, size %d, %v", key, len(got), size, err)
		}
	}
	stored := func(key string) int64 {
		t.Helper()
		_, size, err := client.Stat(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return size
	}

	// A new upload is compressed under its own key.
	if err := b.Store(ctx, "μάθημα/1-σημειώσεις.pdf", bytes.NewReader(file), int64(len(file)), TypePDF); err != nil {
		t.Fatal(err)
	}
	if s := stored(MaterialPrefix + "μάθημα/1-σημειώσεις.pdf"); s >= int64(len(file))/10 {
		t.Errorf("stored %d of %d bytes", s, len(file))
	}
	read("μάθημα/1-σημειώσεις.pdf", file)

	// An object stored before compression existed is read as it is.
	if err := b.put(ctx, MaterialPrefix+"old.pdf", bytes.NewReader(file), int64(len(file)), TypePDF); err != nil {
		t.Fatal(err)
	}
	read("old.pdf", file)

	// The members' note databases go in as they are, and a missing one is no
	// error.
	var buf bytes.Buffer
	if found, err := b.Fetch(ctx, "user-notes/none.sqlite", &buf); found || err != nil {
		t.Fatalf("missing object: %v %v", found, err)
	}
	dbPath := t.TempDir() + "/n.db"
	if err := os.WriteFile(dbPath, []byte("SQLite format 3\x00 data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.PutFile(ctx, "user-notes/1.sqlite", dbPath, "application/vnd.sqlite3"); err != nil {
		t.Fatal(err)
	}
	if found, err := b.Fetch(ctx, "user-notes/1.sqlite", &buf); !found || err != nil || !strings.HasSuffix(buf.String(), " data") {
		t.Fatalf("fetch: %v %v %q", found, err, buf.String())
	}

	// Empty and tiny files, and a tiny plain one shorter than the header.
	for _, data := range [][]byte{{}, []byte("x")} {
		if err := b.Store(ctx, "small", bytes.NewReader(data), int64(len(data)), TypePDF); err != nil {
			t.Fatal(err)
		}
		read("small", data)
	}
	if err := b.put(ctx, MaterialPrefix+"tiny", bytes.NewReader([]byte("abc")), 3, TypePDF); err != nil {
		t.Fatal(err)
	}
	read("tiny", []byte("abc"))
}
