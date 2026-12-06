package api

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/go-chi/chi/v5"
)

// mountWebClientStatic optionally serves the compiled commercial web-client SPA at `/`
// when WEB_DIST_DIR is configured (e.g. /app/web_dist in Docker production),
// leaving /api/*, /ws, and /admin/* untouched.
func (s *Server) mountWebClientStatic(r chi.Router) {
	dir := strings.TrimSpace(s.cfg.WebDistDir)
	if dir == "" {
		if info, err := os.Stat("./web_dist"); err == nil && info.IsDir() {
			dir = "./web_dist"
		}
	}
	if dir == "" {
		return
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return
	}
	indexPath := filepath.Join(dir, "index.html")
	if _, err := os.Stat(indexPath); err != nil {
		return
	}

	fsHandler := http.FileServer(http.Dir(dir))
	serveWeb := func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.Path
		if strings.HasPrefix(p, "/api/") || p == "/ws" || strings.HasPrefix(p, "/admin") {
			http.NotFound(w, req)
			return
		}
		clean := path.Clean("/" + p)
		rel := strings.TrimPrefix(clean, "/")
		if rel == "" {
			rel = "index.html"
		}
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if st, err := os.Stat(full); err == nil && !st.IsDir() {
			switch strings.ToLower(filepath.Ext(full)) {
			case ".js", ".mjs":
				w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			case ".css":
				w.Header().Set("Content-Type", "text/css; charset=utf-8")
			case ".wasm":
				w.Header().Set("Content-Type", "application/wasm")
			case ".svg":
				w.Header().Set("Content-Type", "image/svg+xml")
			case ".tgs":
				w.Header().Set("Content-Type", "application/gzip")
			}
			// Immutable cache for hashed assets; no-cache for index.html
			if rel == "index.html" || strings.HasSuffix(rel, ".html") {
				w.Header().Set("Cache-Control", "no-cache")
			} else if strings.HasPrefix(rel, "assets/") || strings.Contains(rel, ".") {
				w.Header().Set("Cache-Control", "public, max-age=604800")
			}
			fsHandler.ServeHTTP(w, req)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, req, indexPath)
	}

	r.Get("/", serveWeb)
	r.Head("/", serveWeb)
	r.NotFound(serveWeb)
}
