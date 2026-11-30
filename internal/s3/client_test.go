package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSigV4AWSVector verifies our signer against the official AWS S3 SigV4
// GET Object example from the AWS documentation.
func TestSigV4AWSVector(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-9")

	ts := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	signRequest(req, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", emptyPayloadHash, ts)

	const wantAuth = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != wantAuth {
		t.Fatalf("Authorization:\ngot:  %s\nwant: %s", got, wantAuth)
	}
}

// TestSigV4AWSListVector verifies the official AWS S3 SigV4 GET Bucket
// (with query parameters) example.
func TestSigV4AWSListVector(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	signRequest(req, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", emptyPayloadHash, ts)

	const wantAuth = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"
	if got := req.Header.Get("Authorization"); got != wantAuth {
		t.Fatalf("Authorization:\ngot:  %s\nwant: %s", got, wantAuth)
	}
}

func TestSigV4UnsignedPayloadAndHeaderTrim(t *testing.T) {
	req, err := http.NewRequest(http.MethodPut, "https://examplebucket.s3.amazonaws.com/key", strings.NewReader("stream"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Amz-Meta-Test", "  a   b\tc  ")
	ts := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	signRequest(req, "AKID", "SECRET", "eu-central-1", "", ts)

	if got := req.Header.Get("X-Amz-Content-Sha256"); got != unsignedPayload {
		t.Fatalf("X-Amz-Content-Sha256 = %q, want %q", got, unsignedPayload)
	}
	if got := req.Header.Get("X-Amz-Date"); got != "20250102T030405Z" {
		t.Fatalf("X-Amz-Date = %q", got)
	}
	auth := req.Header.Get("Authorization")
	if !strings.Contains(auth, "Credential=AKID/20250102/eu-central-1/s3/aws4_request") {
		t.Fatalf("unexpected Authorization: %s", auth)
	}
	if !strings.Contains(auth, "SignedHeaders=host;x-amz-content-sha256;x-amz-date;x-amz-meta-test") {
		t.Fatalf("unexpected SignedHeaders: %s", auth)
	}
}

func TestURLBuildingAndConfig(t *testing.T) {
	if _, err := New(Config{Endpoint: "://bad", Bucket: "b"}); err == nil {
		t.Fatal("expected error for bad endpoint")
	}
	if _, err := New(Config{Endpoint: "ftp://example.com", Bucket: "b"}); err == nil {
		t.Fatal("expected error for unsupported scheme")
	}
	if _, err := New(Config{Endpoint: "https://example.com", Bucket: ""}); err == nil {
		t.Fatal("expected error for empty bucket")
	}

	vhost, err := New(Config{
		Endpoint:  "https://t3.storageapi.dev",
		AccessKey: "k",
		SecretKey: "s",
		Bucket:    "my-bucket",
		PathStyle: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if vhost.region != defaultRegion {
		t.Fatalf("default region = %q, want %q", vhost.region, defaultRegion)
	}
	u := vhost.buildURL("μάθημα/1-σημειώσεις.pdf", nil)
	if u.Scheme != "https" || u.Host != "my-bucket.t3.storageapi.dev" {
		t.Fatalf("vhost url = %s", u)
	}
	wantEscaped := "/%CE%BC%CE%AC%CE%B8%CE%B7%CE%BC%CE%B1/1-%CF%83%CE%B7%CE%BC%CE%B5%CE%B9%CF%8E%CF%83%CE%B5%CE%B9%CF%82.pdf"
	if u.EscapedPath() != wantEscaped {
		t.Fatalf("EscapedPath = %q, want %q", u.EscapedPath(), wantEscaped)
	}

	pathClient, err := New(Config{
		Endpoint:  "http://127.0.0.1:9000",
		Region:    "auto",
		AccessKey: "k",
		SecretKey: "s",
		Bucket:    "my-bucket",
		PathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	u2 := pathClient.buildURL("a/b c+d.txt", url.Values{"prefix": {"a/b"}})
	if u2.Scheme != "http" || u2.Host != "127.0.0.1:9000" {
		t.Fatalf("path url = %s", u2)
	}
	if u2.EscapedPath() != "/my-bucket/a/b%20c%2Bd.txt" {
		t.Fatalf("EscapedPath = %q", u2.EscapedPath())
	}
	if u2.RawQuery != "prefix=a%2Fb" {
		t.Fatalf("RawQuery = %q", u2.RawQuery)
	}
}

// mockS3 is an in-memory S3 server for httptest.Server tests.
type mockS3 struct {
	mu          sync.Mutex
	buckets     map[string]bool
	objects     map[string]mockObj // key: bucket/key
	uploads     map[string]*mockUpload
	nextUpload  int
	aborted     []string
	failPart    int    // if > 0, fail UploadPart with this partNumber
	completeErr string // if non-empty, return HTTP 200 with <Error><Code>completeErr</Code></Error>
	pageSize    int    // max keys per ListObjectsV2 page
	lastHost    string
	lastAuth    string
}

type mockObj struct {
	data        []byte
	etag        string
	contentType string
}

type mockUpload struct {
	bucket      string
	key         string
	contentType string
	parts       map[int][]byte
}

func newMockS3() *mockS3 {
	return &mockS3{
		buckets:  map[string]bool{"test-bucket": true},
		objects:  make(map[string]mockObj),
		uploads:  make(map[string]*mockUpload),
		pageSize: 2,
	}
}

func (m *mockS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.lastHost = r.Host
	m.lastAuth = r.Header.Get("Authorization")
	if !strings.HasPrefix(m.lastAuth, "AWS4-HMAC-SHA256 ") {
		writeXMLError(w, http.StatusForbidden, "AccessDenied", "missing sigv4")
		return
	}

	// Determine bucket and key (supports both virtual-hosted and path-style).
	var bucket, key string
	if b, _, ok := strings.Cut(r.Host, ".s3.test"); ok {
		bucket = b
		key = strings.TrimPrefix(r.URL.Path, "/")
	} else {
		trimmed := strings.TrimPrefix(r.URL.Path, "/")
		bucket, key, _ = strings.Cut(trimmed, "/")
	}

	// Bucket operations.
	if key == "" {
		switch r.Method {
		case http.MethodHead:
			if !m.buckets[bucket] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		case http.MethodPut:
			m.buckets[bucket] = true
			w.WriteHeader(http.StatusOK)
			return
		case http.MethodGet:
			if !m.buckets[bucket] {
				writeXMLError(w, http.StatusNotFound, "NoSuchBucket", "no bucket")
				return
			}
			m.handleList(w, r, bucket)
			return
		}
	}

	if !m.buckets[bucket] {
		writeXMLError(w, http.StatusNotFound, "NoSuchBucket", "no bucket")
		return
	}

	q := r.URL.Query()
	fullKey := bucket + "/" + key

	// Multipart operations.
	if r.Method == http.MethodPost && q.Has("uploads") {
		m.nextUpload++
		uid := fmt.Sprintf("up-%d", m.nextUpload)
		m.uploads[uid] = &mockUpload{
			bucket:      bucket,
			key:         key,
			contentType: r.Header.Get("Content-Type"),
			parts:       make(map[int][]byte),
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, uid)
		return
	}
	if r.Method == http.MethodPut && q.Has("uploadId") {
		uid := q.Get("uploadId")
		pn, _ := strconv.Atoi(q.Get("partNumber"))
		if m.failPart > 0 && pn == m.failPart {
			writeXMLError(w, http.StatusInternalServerError, "InternalError", "injected part failure")
			return
		}
		up, ok := m.uploads[uid]
		if !ok {
			writeXMLError(w, http.StatusNotFound, "NoSuchUpload", "no upload")
			return
		}
		body, _ := io.ReadAll(r.Body)
		if !verifyContentMD5(r.Header.Get("Content-MD5"), body) {
			writeXMLError(w, http.StatusBadRequest, "BadDigest", "md5 mismatch")
			return
		}
		up.parts[pn] = body
		etag := md5Hex(body)
		w.Header().Set("ETag", `"`+etag+`"`)
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method == http.MethodPost && q.Has("uploadId") {
		uid := q.Get("uploadId")
		if m.completeErr != "" {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, `<Error><Code>%s</Code><Message>complete failed</Message></Error>`, m.completeErr)
			return
		}
		up, ok := m.uploads[uid]
		if !ok {
			writeXMLError(w, http.StatusNotFound, "NoSuchUpload", "no upload")
			return
		}
		var req completeMultipartRequest
		if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
			writeXMLError(w, http.StatusBadRequest, "MalformedXML", err.Error())
			return
		}
		var combined bytes.Buffer
		for _, p := range req.Parts {
			combined.Write(up.parts[p.PartNumber])
		}
		data := combined.Bytes()
		etag := md5Hex(data) + "-" + strconv.Itoa(len(req.Parts))
		m.objects[fullKey] = mockObj{data: data, etag: etag, contentType: up.contentType}
		delete(m.uploads, uid)
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `<CompleteMultipartUploadResult><ETag>"%s"</ETag></CompleteMultipartUploadResult>`, etag)
		return
	}
	if r.Method == http.MethodDelete && q.Has("uploadId") {
		uid := q.Get("uploadId")
		m.aborted = append(m.aborted, uid)
		delete(m.uploads, uid)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// Single-object operations.
	switch r.Method {
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		if cmd5 := r.Header.Get("Content-MD5"); cmd5 != "" && !verifyContentMD5(cmd5, body) {
			writeXMLError(w, http.StatusBadRequest, "BadDigest", "md5 mismatch")
			return
		}
		cur, exists := m.objects[fullKey]
		if inm := r.Header.Get("If-None-Match"); inm == "*" && exists {
			writeXMLError(w, http.StatusPreconditionFailed, "PreconditionFailed", "already exists")
			return
		}
		if im := r.Header.Get("If-Match"); im != "" {
			want := cleanETag(im)
			if !exists || cur.etag != want {
				writeXMLError(w, http.StatusPreconditionFailed, "PreconditionFailed", "etag mismatch")
				return
			}
		}
		etag := md5Hex(body)
		m.objects[fullKey] = mockObj{data: body, etag: etag, contentType: r.Header.Get("Content-Type")}
		w.Header().Set("ETag", `"`+etag+`"`)
		w.WriteHeader(http.StatusOK)

	case http.MethodGet:
		obj, exists := m.objects[fullKey]
		if !exists {
			writeXMLError(w, http.StatusNotFound, "NoSuchKey", "not found")
			return
		}
		w.Header().Set("ETag", `"`+obj.etag+`"`)
		w.Header().Set("Content-Type", obj.contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.data)

	case http.MethodHead:
		obj, exists := m.objects[fullKey]
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", `"`+obj.etag+`"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.WriteHeader(http.StatusOK)

	case http.MethodDelete:
		if _, exists := m.objects[fullKey]; !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(m.objects, fullKey)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (m *mockS3) handleList(w http.ResponseWriter, r *http.Request, bucket string) {
	prefix := r.URL.Query().Get("prefix")
	token := r.URL.Query().Get("continuation-token")
	bucketPrefix := bucket + "/"
	var keys []string
	for fk := range m.objects {
		if !strings.HasPrefix(fk, bucketPrefix) {
			continue
		}
		k := strings.TrimPrefix(fk, bucketPrefix)
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	start := 0
	if token != "" {
		start, _ = strconv.Atoi(token)
	}
	end := start + m.pageSize
	truncated := false
	nextToken := ""
	if end < len(keys) {
		truncated = true
		nextToken = strconv.Itoa(end)
	} else {
		end = len(keys)
	}

	var sb strings.Builder
	sb.WriteString(`<ListBucketResult>`)
	for _, k := range keys[start:end] {
		fmt.Fprintf(&sb, `<Contents><Key>%s</Key></Contents>`, k)
	}
	fmt.Fprintf(&sb, `<IsTruncated>%v</IsTruncated>`, truncated)
	if nextToken != "" {
		fmt.Fprintf(&sb, `<NextContinuationToken>%s</NextContinuationToken>`, nextToken)
	}
	sb.WriteString(`</ListBucketResult>`)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, sb.String())
}

func writeXMLError(w http.ResponseWriter, status int, code, msg string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, `<Error><Code>%s</Code><Message>%s</Message></Error>`, code, msg)
}

func md5Hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

func verifyContentMD5(hdr string, body []byte) bool {
	sum := md5.Sum(body)
	return hdr == base64.StdEncoding.EncodeToString(sum[:])
}

func TestClientOperationsPathStyle(t *testing.T) {
	m := newMockS3()
	ts := httptest.NewServer(m)
	defer ts.Close()

	c, err := New(Config{
		Endpoint:  ts.URL,
		Region:    "us-east-1",
		AccessKey: "test-key",
		SecretKey: "test-secret",
		Bucket:    "test-bucket",
		PathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	c.partSize = 16 // small part size for fast multipart testing

	ctx := context.Background()

	// BucketExists
	ok, err := c.BucketExists(ctx)
	if err != nil || !ok {
		t.Fatalf("BucketExists = %v, %v", ok, err)
	}

	// Get/Open missing -> ErrNotFound
	var buf bytes.Buffer
	if _, err := c.Get(ctx, "missing", &buf); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing err = %v, want ErrNotFound", err)
	}

	// Single Put + Get + Open + Stat
	payload := []byte("hello world")
	if err := c.Put(ctx, "μάθημα/hello.txt", bytes.NewReader(payload), int64(len(payload)), "text/plain"); err != nil {
		t.Fatal(err)
	}
	etag, err := c.Get(ctx, "μάθημα/hello.txt", &buf)
	if err != nil || !bytes.Equal(buf.Bytes(), payload) || etag == "" {
		t.Fatalf("Get = %q, etag=%q, err=%v", buf.String(), etag, err)
	}
	rc, openEtag, size, err := c.Open(ctx, "μάθημα/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, payload) || openEtag != etag || size != int64(len(payload)) {
		t.Fatalf("Open mismatch: %q etag=%q size=%d", got, openEtag, size)
	}
	statEtag, statSize, err := c.Stat(ctx, "μάθημα/hello.txt")
	if err != nil || statEtag != etag || statSize != int64(len(payload)) {
		t.Fatalf("Stat = %q, %d, %v", statEtag, statSize, err)
	}

	// PutIf conditional writes
	e1, err := c.PutIf(ctx, "cond.json", []byte(`{"v":1}`), "", "application/json")
	if err != nil || e1 == "" {
		t.Fatalf("PutIf create = %q, %v", e1, err)
	}
	if _, err := c.PutIf(ctx, "cond.json", []byte(`{"v":2}`), "", "application/json"); !errors.Is(err, ErrConflict) {
		t.Fatalf("PutIf duplicate create err = %v, want ErrConflict", err)
	}
	e2, err := c.PutIf(ctx, "cond.json", []byte(`{"v":3}`), e1, "application/json")
	if err != nil || e2 == "" || e2 == e1 {
		t.Fatalf("PutIf update = %q, %v", e2, err)
	}
	if _, err := c.PutIf(ctx, "cond.json", []byte(`{"v":4}`), e1, "application/json"); !errors.Is(err, ErrConflict) {
		t.Fatalf("PutIf stale etag err = %v, want ErrConflict", err)
	}

	// Delete (existing + missing both succeed)
	if err := c.Delete(ctx, "cond.json"); err != nil {
		t.Fatalf("Delete existing = %v", err)
	}
	if err := c.Delete(ctx, "cond.json"); err != nil {
		t.Fatalf("Delete missing = %v", err)
	}

	// List with pagination (pageSize = 2, 5 keys)
	for _, k := range []string{"dir/a", "dir/b", "dir/c", "dir/d", "other/x"} {
		if err := c.Put(ctx, k, bytes.NewReader([]byte("x")), 1, "application/octet-stream"); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := c.List(ctx, "dir/")
	if err != nil {
		t.Fatal(err)
	}
	wantKeys := []string{"dir/a", "dir/b", "dir/c", "dir/d"}
	if !slices.Equal(keys, wantKeys) {
		t.Fatalf("List = %v, want %v", keys, wantKeys)
	}
}

func TestMultipartUploadAndAbort(t *testing.T) {
	m := newMockS3()
	ts := httptest.NewServer(m)
	defer ts.Close()

	c, err := New(Config{
		Endpoint:  ts.URL,
		Region:    "us-east-1",
		AccessKey: "k",
		SecretKey: "s",
		Bucket:    "test-bucket",
		PathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	c.partSize = 10
	ctx := context.Background()

	// Known size > partSize (25 bytes -> 3 parts: 10, 10, 5)
	big := []byte("0123456789abcdefghijKLMNO")
	if err := c.Put(ctx, "big", bytes.NewReader(big), int64(len(big)), "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if _, err := c.Get(ctx, "big", &got); err != nil || !bytes.Equal(got.Bytes(), big) {
		t.Fatalf("big roundtrip = %q, %v", got.String(), err)
	}

	// Unknown size (-1) > partSize
	if err := c.Put(ctx, "stream-big", bytes.NewReader(big), -1, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	got.Reset()
	if _, err := c.Get(ctx, "stream-big", &got); err != nil || !bytes.Equal(got.Bytes(), big) {
		t.Fatalf("stream-big roundtrip = %q, %v", got.String(), err)
	}

	// Unknown size (-1) <= partSize and empty
	for _, tc := range []struct {
		key  string
		data []byte
	}{
		{"stream-small", []byte("hi")},
		{"stream-empty", nil},
	} {
		if err := c.Put(ctx, tc.key, bytes.NewReader(tc.data), -1, "application/octet-stream"); err != nil {
			t.Fatalf("%s: %v", tc.key, err)
		}
		got.Reset()
		if _, err := c.Get(ctx, tc.key, &got); err != nil || !bytes.Equal(got.Bytes(), tc.data) {
			t.Fatalf("%s roundtrip = %q, %v", tc.key, got.String(), err)
		}
	}

	// Failure on part 2 must trigger AbortMultipartUpload.
	m.failPart = 2
	if err := c.Put(ctx, "fail-part", bytes.NewReader(big), int64(len(big)), "application/octet-stream"); err == nil {
		t.Fatal("expected error when part 2 fails")
	}
	m.failPart = 0
	if len(m.aborted) != 1 {
		t.Fatalf("aborted uploads = %v, want 1", m.aborted)
	}

	// HTTP 200 XML <Error> on CompleteMultipartUpload must return error and abort.
	m.completeErr = "InternalError"
	if err := c.Put(ctx, "fail-complete", bytes.NewReader(big), int64(len(big)), "application/octet-stream"); err == nil {
		t.Fatal("expected error on CompleteMultipartUpload XML error")
	}
	m.completeErr = ""
	if len(m.aborted) != 2 {
		t.Fatalf("aborted uploads = %v, want 2", m.aborted)
	}
}

func TestVirtualHostedStyleAndBucketCreate(t *testing.T) {
	m := newMockS3()
	ts := httptest.NewServer(m)
	defer ts.Close()

	// Route *.s3.test to the httptest.Server so we test real virtual-hosted Host headers.
	hc := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
			},
		},
	}

	c, err := New(Config{
		Endpoint:   "http://s3.test",
		Region:     "auto",
		AccessKey:  "k",
		SecretKey:  "s",
		Bucket:     "new-bucket",
		PathStyle:  false,
		HTTPClient: hc,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	ok, err := c.BucketExists(ctx)
	if err != nil || ok {
		t.Fatalf("BucketExists before create = %v, %v", ok, err)
	}
	if m.lastHost != "new-bucket.s3.test" {
		t.Fatalf("Host = %q, want new-bucket.s3.test", m.lastHost)
	}
	if err := c.CreateBucket(ctx); err != nil {
		t.Fatal(err)
	}
	ok, err = c.BucketExists(ctx)
	if err != nil || !ok {
		t.Fatalf("BucketExists after create = %v, %v", ok, err)
	}
	if err := c.Put(ctx, "a/b.txt", strings.NewReader("ok"), 2, "text/plain"); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := c.Get(ctx, "a/b.txt", &buf); err != nil || buf.String() != "ok" {
		t.Fatalf("Get = %q, %v", buf.String(), err)
	}
}
