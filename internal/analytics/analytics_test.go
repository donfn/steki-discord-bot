package analytics

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// collector captures batches sent over HTTP by Client.
type collector struct {
	mu       sync.Mutex
	got      []captureEvent
	apiKeys  []string
	urls     []string
	encoding []string
}

func newTestClient(t *testing.T) (*Client, *collector) {
	t.Helper()
	col := &collector{}
	httpClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Errorf("gzip reader: %v", err)
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		}
		defer gz.Close()
		var payload batchPayload
		if err := json.NewDecoder(gz).Decode(&payload); err != nil {
			t.Errorf("decode payload: %v", err)
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		}
		col.mu.Lock()
		col.apiKeys = append(col.apiKeys, payload.APIKey)
		col.urls = append(col.urls, r.URL.String())
		col.encoding = append(col.encoding, r.Header.Get("Content-Encoding"))
		col.got = append(col.got, payload.Batch...)
		col.mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"status":1}`)),
			Header:     make(http.Header),
		}, nil
	})}
	c := newClient("phc_test_key", "https://eu.i.posthog.com", slog.New(slog.NewTextHandler(io.Discard, nil)), httpClient)
	return c, col
}

func TestNilClientDropsEverything(t *testing.T) {
	var c *Client
	c.Capture("x", nil)
	c.Close()
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	if c.Middleware(h) == nil {
		t.Fatal("nil client must pass the handler through")
	}

	var zero Client
	zero.Capture("x", map[string]any{"count": 1})
	zero.Close()

	got, err := New("", "https://eu.i.posthog.com", nil)
	if err != nil || got != nil {
		t.Fatalf("New with empty key = (%v, %v), want (nil, nil)", got, err)
	}
}

func TestCaptureIsAnonymousAndDropsAnythingThatCouldIdentify(t *testing.T) {
	c, col := newTestClient(t)
	c.Capture("e", map[string]any{
		"channel_id":       "7",
		"count":            3,
		"banned":           true,
		"attachment_types": []string{"image/png"},
		"username":         "someone",
		"email":            "someone@hmu.gr",
		"reason":           "free text",
		"title":            "free text",
		"user_id":          "42",
		"owner":            "42",
		"hashes":           []string{"abc"},
		"command":          strings.Repeat("x", 500),
	})
	c.Close()

	if len(col.got) != 1 {
		t.Fatalf("got %d events, want 1", len(col.got))
	}
	if col.urls[0] != "https://eu.i.posthog.com/batch/" || col.apiKeys[0] != "phc_test_key" || col.encoding[0] != "gzip" {
		t.Fatalf("request metadata: url=%q key=%q enc=%q", col.urls[0], col.apiKeys[0], col.encoding[0])
	}
	e := col.got[0]
	if e.DistinctID != anonymous || e.Properties["$process_person_profile"] != false || e.Properties["$geoip_disable"] != true {
		t.Fatalf("event is not anonymous/geoip-disabled: %+v", e)
	}
	for _, k := range []string{"username", "email", "reason", "title", "user_id", "owner", "hashes"} {
		if _, leaked := e.Properties[k]; leaked {
			t.Errorf("property %q was sent", k)
		}
	}
	p := e.Properties
	if p["channel_id"] != "7" || p["count"] != float64(3) || p["banned"] != true {
		t.Fatalf("properties = %+v", p)
	}
	if got := p["command"].(string); len(got) != maxLabel {
		t.Fatalf("label not clipped: %d bytes", len(got))
	}
	if types, _ := p["attachment_types"].([]any); len(types) != 1 || types[0] != "image/png" {
		t.Fatalf("attachment types lost: %+v", p)
	}
}

func TestMiddlewareRecordsRouteStatusAndTags(t *testing.T) {
	c, col := newTestClient(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /materials/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		Tag(r.Context(), "channel_id", "7")
		w.WriteHeader(http.StatusGone)
	})
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	h := c.Middleware(mux)

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/materials/files/9?t=secret-token", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/wp-login.php", nil))
	c.Close()

	if len(col.got) != 1 {
		t.Fatalf("got %d events, want 1 (health and unrouted requests are skipped)", len(col.got))
	}
	e := col.got[0]
	if e.DistinctID != anonymous || e.Event != "http_request" {
		t.Fatalf("event = %+v", e)
	}
	p := e.Properties
	if p["route"] != "GET /materials/files/{id}" || p["status"] != float64(http.StatusGone) || p["channel_id"] != "7" {
		t.Fatalf("properties = %+v", p)
	}
	for k, v := range p {
		if s, ok := v.(string); ok && strings.Contains(s, "secret-token") {
			t.Fatalf("property %s leaks the query string: %q", k, s)
		}
	}
	for _, k := range []string{"path", "user_agent"} {
		if _, ok := p[k]; ok {
			t.Fatalf("property %s should not be sent", k)
		}
	}
}

func TestCaptureNeverBlocksWhenQueueFull(t *testing.T) {
	c := &Client{
		events: make(chan captureEvent, 2),
	}
	for range 10 {
		c.Capture("burst", map[string]any{"count": 1})
	}
	if len(c.events) != 2 {
		t.Fatalf("queue len = %d, want 2", len(c.events))
	}
}

func TestTagOutsideRequestIsNoop(t *testing.T) {
	Tag(t.Context(), "k", "v")
}
