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

	spaCSP := "default-src 'self' blob: data: https://cdn.aiwl2027.com https://dl.aiwl2027.com https://app.aiwl2027.com; " +
		"script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval' blob: https://cdn.aiwl2027.com https://dl.aiwl2027.com https://app.aiwl2027.com; " +
		"style-src 'self' 'unsafe-inline' https://cdn.aiwl2027.com https://app.aiwl2027.com; " +
		"img-src 'self' data: blob: https://cdn.aiwl2027.com https://dl.aiwl2027.com https://app.aiwl2027.com https:; " +
		"media-src 'self' data: blob: https://cdn.aiwl2027.com https://dl.aiwl2027.com https://app.aiwl2027.com https:; " +
		"font-src 'self' data: https://cdn.aiwl2027.com https://app.aiwl2027.com; " +
		"connect-src 'self' wss: ws: blob: data: https://cdn.aiwl2027.com https://dl.aiwl2027.com https://app.aiwl2027.com https:; " +
		"frame-src 'self' blob: data: https://app.aiwl2027.com https://cdn.aiwl2027.com https:; " +
		"worker-src 'self' blob:; object-src 'none'; base-uri 'self'"

	fsHandler := http.FileServer(http.Dir(dir))
	serveWeb := func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.Path
		if strings.HasPrefix(p, "/api/") || p == "/ws" || strings.HasPrefix(p, "/admin") || strings.HasPrefix(p, "/showcase") || strings.HasPrefix(p, "/uploads/") {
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
			case ".avif":
				w.Header().Set("Content-Type", "image/avif")
			case ".tgs":
				w.Header().Set("Content-Type", "application/x-tgsticker")
			case ".json":
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
			}
			// Never cache index.html or fdb-version.json; immutable cache for versioned assets, stickers, and emojis
			if rel == "index.html" || rel == "fdb-version.json" || strings.HasSuffix(rel, ".html") {
				w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
				if rel == "index.html" || strings.HasSuffix(rel, ".html") {
					w.Header().Set("Content-Security-Policy", spaCSP)
				}
			} else if strings.HasPrefix(rel, "assets/") || strings.HasPrefix(rel, "stickers/") || strings.HasPrefix(rel, "img-apple-64/") {
				w.Header().Del("Vary")
				w.Header().Set("Access-Control-Allow-Origin", "*")
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else if strings.Contains(rel, ".") {
				w.Header().Del("Vary")
				w.Header().Set("Access-Control-Allow-Origin", "*")
				w.Header().Set("Cache-Control", "public, max-age=604800")
			}
			fsHandler.ServeHTTP(w, req)
			return
		}
		if isMissingStaticAssetPath(rel) {
			w.Header().Set("Cache-Control", "no-store")
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Content-Security-Policy", spaCSP)
		http.ServeFile(w, req, indexPath)
	}

	r.Get("/", serveWeb)
	r.Head("/", serveWeb)
	r.NotFound(serveWeb)
}

func isMissingStaticAssetPath(rel string) bool {
	low := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(rel), "/"))
	if low == "" {
		return false
	}
	if strings.HasPrefix(low, "assets/") || strings.HasPrefix(low, "stickers/") || strings.HasPrefix(low, "img-apple-") {
		return true
	}
	switch strings.ToLower(filepath.Ext(low)) {
	case ".js", ".mjs", ".css", ".wasm", ".json", ".png", ".jpg", ".jpeg", ".gif", ".svg", ".ico", ".webp", ".avif", ".woff", ".woff2", ".ttf", ".eot", ".map", ".tgs", ".mp3", ".mp4", ".ogg", ".wav", ".pdf", ".txt", ".xml":
		return true
	}
	return false
}

// mountShowcaseStatic serves the customer showcase site at /showcase/ when SHOWCASE_DIST_DIR
// or ./showcase_dist (or /app/showcase_dist) is present.
func (s *Server) mountShowcaseStatic(r chi.Router) {
	dir := strings.TrimSpace(s.cfg.ShowcaseDistDir)
	if dir == "" {
		for _, cand := range []string{"./showcase_dist", "/app/showcase_dist"} {
			if info, err := os.Stat(cand); err == nil && info.IsDir() {
				dir = cand
				break
			}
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
	serveShowcase := func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.Path
		if p == "/showcase" {
			http.Redirect(w, req, "/showcase/", http.StatusMovedPermanently)
			return
		}
		rel := strings.TrimPrefix(p, "/showcase/")
		clean := path.Clean("/" + rel)
		rel = strings.TrimPrefix(clean, "/")
		if rel == "" {
			rel = "index.html"
		}
		if strings.Contains(rel, "..") {
			http.NotFound(w, req)
			return
		}
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if st, err := os.Stat(full); err == nil && !st.IsDir() {
			switch strings.ToLower(filepath.Ext(full)) {
			case ".html":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
			case ".js", ".mjs":
				w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			case ".css":
				w.Header().Set("Content-Type", "text/css; charset=utf-8")
			case ".svg":
				w.Header().Set("Content-Type", "image/svg+xml")
			case ".tgs":
				w.Header().Set("Content-Type", "application/x-tgsticker")
			case ".json":
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
			}
			http.ServeFile(w, req, full)
			return
		}
		if _, err := os.Stat(indexPath); err == nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
			http.ServeFile(w, req, indexPath)
			return
		}
		http.NotFound(w, req)
	}
	r.Get("/showcase", serveShowcase)
	r.Head("/showcase", serveShowcase)
	r.Get("/showcase/*", serveShowcase)
	r.Head("/showcase/*", serveShowcase)
}

// mountDownloadsStatic serves mirrored desktop/mobile installers from DOWNLOADS_DIR at /downloads/*
// with HTTP Range support so mainland China clients download updates at full speed.
func (s *Server) mountDownloadsStatic(r chi.Router) {
	dir := strings.TrimSpace(s.cfg.DownloadsDir)
	if dir == "" {
		for _, cand := range []string{"./downloads", "/app/downloads", "/opt/fadianbao/downloads"} {
			if info, err := os.Stat(cand); err == nil && info.IsDir() {
				dir = cand
				break
			}
		}
	}
	if dir == "" {
		return
	}
	serveDownload := func(w http.ResponseWriter, req *http.Request) {
		rel := strings.TrimPrefix(req.URL.Path, "/downloads/")
		clean := path.Clean("/" + rel)
		rel = strings.TrimPrefix(clean, "/")
		if rel == "" || strings.Contains(rel, "..") {
			http.NotFound(w, req)
			return
		}
		full := filepath.Join(dir, filepath.FromSlash(rel))
		st, err := os.Stat(full)
		if err != nil || st.IsDir() {
			http.NotFound(w, req)
			return
		}
		w.Header().Del("Vary")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("Content-Disposition", `attachment; filename="`+sanitizeFilenameForHeader(filepath.Base(full))+`"`)
		http.ServeFile(w, req, full)
	}
	r.Get("/downloads/*", serveDownload)
	r.Head("/downloads/*", serveDownload)
}
