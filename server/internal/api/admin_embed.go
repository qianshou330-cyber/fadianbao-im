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
			if ext := filepath.Ext(clean); ext == ".js" {
				w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			} else if ext == ".css" {
				w.Header().Set("Content-Type", "text/css; charset=utf-8")
			}
			http.StripPrefix("/admin", http.FileServer(http.FS(fileSystem))).ServeHTTP(w, req)
			return
		}
		// SPA history fallback -> index.html
		idx, err := fs.ReadFile(fileSystem, "index.html")
		if err != nil {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(idx)
	}

	r.Get("/admin", func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "/admin/", http.StatusMovedPermanently)
	})
	r.Get("/admin/*", serveSPA)
}
