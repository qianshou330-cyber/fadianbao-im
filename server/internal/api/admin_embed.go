package api

import (
	"embed"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/go-chi/chi/v5"
)

//go:embed all:admin_dist
var embeddedAdminFS embed.FS

func (s *Server) mountAdminConsoleStatic(r chi.Router) {
	var fileSystem fs.FS
	if dir := strings.TrimSpace(s.cfg.AdminDistDir); dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			fileSystem = os.DirFS(dir)
		}
	}
	if fileSystem == nil {
		sub, err := fs.Sub(embeddedAdminFS, "admin_dist")
		if err == nil {
			fileSystem = sub
		}
	}
	if fileSystem == nil {
		return
	}

	adminCSP := "default-src 'self'; " +
		"script-src 'self'; " +
		"style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data: blob: https:; " +
		"media-src 'self' data: blob: https:; " +
		"font-src 'self' data:; " +
		"connect-src 'self' ws: wss: https:; " +
		"frame-ancestors 'none'; object-src 'none'; base-uri 'self'"

	setAdminSecHeaders := func(w http.ResponseWriter) {
		w.Header().Set("Content-Security-Policy", adminCSP)
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
	}

	serveSPA := func(w http.ResponseWriter, req *http.Request) {
		rel := strings.TrimPrefix(req.URL.Path, "/admin")
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			rel = "index.html"
		}
		clean := path.Clean("/" + rel)
		clean = strings.TrimPrefix(clean, "/")

		if f, err := fileSystem.Open(clean); err == nil {
			_ = f.Close()
			setAdminSecHeaders(w)
			if ext := filepath.Ext(clean); ext == ".js" {
				w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			} else if ext == ".css" {
				w.Header().Set("Content-Type", "text/css; charset=utf-8")
			}
			if clean == "index.html" || strings.HasSuffix(clean, ".html") {
				w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
			}
			http.StripPrefix("/admin", http.FileServer(http.FS(fileSystem))).ServeHTTP(w, req)
			return
		}
		if isMissingStaticAssetPath(clean) {
			setAdminSecHeaders(w)
			w.Header().Set("Cache-Control", "no-store")
			http.NotFound(w, req)
			return
		}
		// SPA history fallback -> index.html
		idx, err := fs.ReadFile(fileSystem, "index.html")
		if err != nil {
			http.NotFound(w, req)
			return
		}
		setAdminSecHeaders(w)
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(idx)
	}

	r.Get("/admin", func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "/admin/", http.StatusMovedPermanently)
	})
	r.Get("/admin/*", serveSPA)
}
