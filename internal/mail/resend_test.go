package mail

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func testLink() Link {
	return Link{
		URL:        "https://steki.example/link?t=a.b.c&x=1",
		Username:   `Μαρία <script>alert(1)</script>`,
		AvatarURL:  "https://cdn.discordapp.com/embed/avatars/3.png",
		Email:      "th12345@edu.hmu.gr",
		UniName:    "Ελληνικό Μεσογειακό Πανεπιστήμιο",
		UniLogoURL: "https://steki.example/verify/uni/hmu.png",
		LogoURL:    "https://steki.example/verify/logo.png",
		ValidFor:   30 * time.Minute,
	}
}

func TestHTMLBodyEscapesAndFillsEverything(t *testing.T) {
	body := htmlBody(testLink())
	if strings.Contains(body, "<script>") {
		t.Fatal("member-controlled name was not escaped")
	}
	if strings.Contains(body, "{{") {
		t.Fatal("a placeholder was left unfilled")
	}
	if strings.Contains(body, "cid:") {
		t.Fatal("unexpected inline cid attachment reference in HTML body")
	}
	for _, want := range []string{
		"https://steki.example/link?t=a.b.c&amp;x=1",
		"th12345<wbr>@edu.hmu.gr",
		"https://steki.example/verify/logo.png",
		"/verify/uni/hmu.png",
		"embed/avatars/3.png",
		"Ελληνικό Μεσογειακό Πανεπιστήμιο",
		"Σύνδεσε τον λογαριασμό σου",
		"30 λεπτά",
		"Σύνδεση λογαριασμού",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("email lacks %q", want)
		}
	}
	// STEKI_EMAIL_PREVIEW=path writes the rendered email for a visual check.
	if p := os.Getenv("STEKI_EMAIL_PREVIEW"); p != "" {
		l := testLink()
		l.Username = "Μαρία Παπαδάκη"
		l.URL, l.UniLogoURL, l.LogoURL = "http://localhost:8099/link", "http://localhost:8099/verify/uni/hmu.png",
			"http://localhost:8099/verify/logo.png"
		if err := os.WriteFile(p, []byte(htmlBody(l)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlainBodyHasLinkAndExpiry(t *testing.T) {
	body := plainBody(testLink())
	if !strings.Contains(body, "https://steki.example/link?t=a.b.c&x=1") || !strings.Contains(body, "30 λεπτά") {
		t.Fatalf("plain body = %q", body)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSendVerificationLinkPayloadAndRetry(t *testing.T) {
	l := testLink()

	var attempts int
	var gotReq resendEmailRequest
	var gotRaw map[string]any
	var gotAuth, gotURL, gotCT string

	m := New("re_test_key", "Steki <steki@poiw.org>", slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.retryDelay = time.Millisecond
	m.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		attempts++
		gotAuth = r.Header.Get("Authorization")
		gotURL = r.URL.String()
		gotCT = r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &gotReq); err != nil {
			t.Errorf("unmarshal request: %v", err)
		}
		if err := json.Unmarshal(body, &gotRaw); err != nil {
			t.Errorf("unmarshal raw request: %v", err)
		}
		if attempts == 1 {
			return &http.Response{
				StatusCode: http.StatusBadGateway,
				Body:       io.NopCloser(strings.NewReader(`{"message":"temporary failure"}`)),
				Header:     make(http.Header),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_123"}`)),
			Header:     make(http.Header),
		}, nil
	})}

	if err := m.SendVerificationLink(t.Context(), l); err != nil {
		t.Fatalf("SendVerificationLink failed: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	if gotURL != resendEmailsURL {
		t.Errorf("url = %q, want %q", gotURL, resendEmailsURL)
	}
	if gotAuth != "Bearer re_test_key" {
		t.Errorf("auth = %q, want Bearer re_test_key", gotAuth)
	}
	if gotCT != "application/json" {
		t.Errorf("content-type = %q, want application/json", gotCT)
	}
	if gotReq.From != "Steki <steki@poiw.org>" || len(gotReq.To) != 1 || gotReq.To[0] != l.Email || gotReq.Subject != subject {
		t.Errorf("envelope = %+v", gotReq)
	}
	if _, hasAttachments := gotRaw["attachments"]; hasAttachments {
		t.Errorf("payload unexpectedly includes attachments: %v", gotRaw["attachments"])
	}
	if !strings.Contains(gotReq.Html, "https://steki.example/verify/logo.png") ||
		!strings.Contains(gotReq.Html, "embed/avatars/3.png") ||
		!strings.Contains(gotReq.Html, "th12345<wbr>@edu.hmu.gr") {
		t.Errorf("html body missing expected HTML header elements")
	}
	if strings.Contains(gotReq.Html, "<script>") || strings.Contains(gotReq.Html, "{{") || strings.Contains(gotReq.Html, "cid:") {
		t.Errorf("html body has unescaped script, placeholder, or cid reference")
	}
	if !strings.Contains(gotReq.Text, l.URL) || !strings.Contains(gotReq.Text, "30 λεπτά") {
		t.Errorf("plain text body = %q", gotReq.Text)
	}
}

func TestSendVerificationLinkFailsAfterRetries(t *testing.T) {
	var attempts int
	m := New("re_test_key", "Steki <steki@poiw.org>", slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.retryDelay = time.Millisecond
	m.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		attempts++
		return &http.Response{
			StatusCode: http.StatusInternalServerError,
			Body:       io.NopCloser(strings.NewReader(`{"message":"boom"}`)),
			Header:     make(http.Header),
		}, nil
	})}

	err := m.SendVerificationLink(t.Context(), testLink())
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("err = %v, want 500 error", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}
