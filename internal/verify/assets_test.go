package verify

import (
	"crypto/sha512"
	"encoding/base64"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAssetsServedWithHeadersAndTypes(t *testing.T) {
	mux := http.NewServeMux()
	v := NewServer(nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	v.Register(mux)
	h := Harden(mux, slog.New(slog.NewTextHandler(io.Discard, nil)))

	cases := []struct {
		path string
		want string
	}{
		{"/verify/assets/altcha@3.3.0/dist/main/altcha.i18n.min.js", "text/javascript; charset=utf-8"},
		{"/verify/assets/pdfjs-dist@4.10.38/legacy/build/pdf.min.mjs", "text/javascript; charset=utf-8"},
		{"/verify/assets/pdfjs-dist@4.10.38/legacy/build/pdf.worker.min.mjs", "text/javascript; charset=utf-8"},
		{"/verify/assets/katex@0.16.11/dist/katex.min.js", "text/javascript; charset=utf-8"},
		{"/verify/assets/katex@0.16.11/dist/katex.min.css", "text/css; charset=utf-8"},
		{"/verify/assets/katex@0.16.11/dist/fonts/KaTeX_Main-Regular.woff2", "font/woff2"},
		{"/verify/assets/marked@15.0.7/marked.min.js", "text/javascript; charset=utf-8"},
		{"/verify/assets/mermaid@11.4.1/dist/mermaid.min.js", "text/javascript; charset=utf-8"},
		{"/verify/assets/fonts/fonts.css", "text/css; charset=utf-8"},
		{"/verify/assets/fonts/commissioner-400-greek.woff2", "font/woff2"},
		{"/verify/assets/fonts/jetbrains-mono-500-latin.woff2", "font/woff2"},
		{"/verify/assets/pdfjs-dist@4.10.38/cmaps/Adobe-GB1-UCS2.bcmap", "application/octet-stream"},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("GET %s: status = %d, want 200", tc.path, w.Code)
			continue
		}
		if got := w.Header().Get("Content-Type"); got != tc.want {
			t.Errorf("GET %s: Content-Type = %q, want %q", tc.path, got, tc.want)
		}
		if got := w.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Errorf("GET %s: Cache-Control = %q", tc.path, got)
		}
		if w.Body.Len() == 0 {
			t.Errorf("GET %s: empty body", tc.path)
		}
	}

	for _, bad := range []string{
		"/verify/assets/",
		"/verify/assets/fonts",
		"/verify/assets/fonts/",
		"/verify/assets/does-not-exist.js",
	} {
		req := httptest.NewRequest(http.MethodGet, bad, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("GET %s: status = %d, want 404", bad, w.Code)
		}
		if got := w.Header().Get("Cache-Control"); strings.Contains(got, "immutable") {
			t.Errorf("GET %s: 404 response must not be immutable: %q", bad, got)
		}
	}

	// Direct traversal attempt bypassing ServeMux path cleaning must 404.
	req := httptest.NewRequest(http.MethodGet, "/verify/assets/../server.go", nil)
	w := httptest.NewRecorder()
	assetsHandler().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("direct traversal status = %d, want 404", w.Code)
	}
}

func TestPinnedAssetsMatchSRI(t *testing.T) {
	pinned := map[string]string{
		"assets/altcha@3.3.0/dist/main/altcha.i18n.min.js":           "sha384-0Krq/S5zXHBeNssopqXEi88IwrdS4xoXSyYrKr6KdRZFhhDHIpSuyHkkcERLXegU",
		"assets/pdfjs-dist@4.10.38/legacy/build/pdf.min.mjs":         "sha384-z/XbAtvhBXJoK+yvYimnFuTCF6/2wTCDSIFD09/HtIfwFtvDKOMdAe5Z3wOChkmW",
		"assets/pdfjs-dist@4.10.38/legacy/build/pdf.worker.min.mjs":  "sha384-vbNBYP03jHFPlgtK4qSXtazEmGfmpTWlSsfq9OiU20MroW/Q9TbaEXiM7PpeWg+6",
		"assets/katex@0.16.11/dist/katex.min.js":                     "sha384-7zkQWkzuo3B5mTepMUcHkMB5jZaolc2xDwL6VFqjFALcbeS9Ggm/Yr2r3Dy4lfFg",
		"assets/katex@0.16.11/dist/katex.min.css":                    "sha384-nB0miv6/jRmo5UMMR1wu3Gz6NLsoTkbqJghGIsx//Rlm+ZU03BU6SQNC66uf4l5+",
		"assets/marked@15.0.7/marked.min.js":                         "sha384-H+hy9ULve6xfxRkWIh/YOtvDdpXgV2fmAGQkIDTxIgZwNoaoBal14Di2YTMR6MzR",
		"assets/mermaid@11.4.1/dist/mermaid.min.js":                  "sha384-rbtjAdnIQE/aQJGEgXrVUlMibdfTSa4PQju4HDhN3sR2PmaKFzhEafuePsl9H/9I",
	}

	for file, want := range pinned {
		data, err := fs.ReadFile(assetsFS, file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		sum := sha512.Sum384(data)
		got := "sha384-" + base64.StdEncoding.EncodeToString(sum[:])
		if got != want {
			t.Errorf("%s: SRI = %s, want %s", file, got, want)
		}
	}
}

func TestNoThirdPartyCDNsInTemplatesOrCSP(t *testing.T) {
	forbidden := []string{"cdn.jsdelivr.net", "fonts.googleapis.com", "fonts.gstatic.com"}

	for _, name := range []string{"page.html", "link.html", "materials.html", "mcp_guide.html"} {
		data, err := fs.ReadFile(pagesFS, name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		body := string(data)
		for _, host := range forbidden {
			if strings.Contains(body, host) {
				t.Errorf("%s still references %q", name, host)
			}
		}
	}

	fontsCSS, err := fs.ReadFile(assetsFS, "assets/fonts/fonts.css")
	if err != nil {
		t.Fatalf("read fonts.css: %v", err)
	}
	for _, host := range forbidden {
		if strings.Contains(string(fontsCSS), host) {
			t.Errorf("fonts.css still references %q", host)
		}
	}

	for name, csp := range map[string]string{"pageCSP": pageCSP, "materialCSP": materialCSP} {
		for _, host := range forbidden {
			if strings.Contains(csp, host) {
				t.Errorf("%s still allows %q: %s", name, host, csp)
			}
		}
	}
}
