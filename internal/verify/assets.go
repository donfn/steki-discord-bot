package verify

import (
	"bytes"
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
)

const assetsPath = "/verify/assets/"

//go:embed assets
var assetsFS embed.FS

// assetsHandler serves the pinned, self-hosted frontend assets embedded in
// assetsFS under assetsPath with immutable caching and explicit Content-Types.
func assetsHandler() http.Handler {
	sub, err := fs.Sub(assetsFS, "assets")
	if err != nil {
		panic(err)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, assetsPath)
		if rel == "" || strings.HasSuffix(rel, "/") || !fs.ValidPath(rel) {
			http.NotFound(w, r)
			return
		}
		info, err := fs.Stat(sub, rel)
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		data, err := fs.ReadFile(sub, rel)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", assetContentType(rel))
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		http.ServeContent(w, r, path.Base(rel), time.Time{}, bytes.NewReader(data))
	})
}

func assetContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".woff2":
		return "font/woff2"
	case ".bcmap", ".pfb":
		return "application/octet-stream"
	}
	if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}
