package httpapi

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// The admin web page: a static build (index.html + assets/) in SERVER_UI,
// built in the image's ui stage. "/" and "/ui/..." serve index.html (the page
// routes on the client); "/assets/..." serves the hashed files. The page itself
// is open like /healthz; the API it calls keeps SERVER_TOKEN.

func uiPath(p string) bool {
	return p == "/" || strings.HasPrefix(p, "/ui/") || p == "/ui" || strings.HasPrefix(p, "/assets/")
}

func (s *server) uiReady() bool {
	if s.Config.UIDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(s.Config.UIDir, "index.html"))
	return err == nil
}

func (s *server) uiFile(w http.ResponseWriter, r *http.Request) {
	if !s.uiReady() {
		http.NotFound(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/assets/") {
		clean := path.Clean(r.URL.Path)
		if !strings.HasPrefix(clean, "/assets/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		http.ServeFile(w, r, filepath.Join(s.Config.UIDir, filepath.FromSlash(clean)))
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, r, filepath.Join(s.Config.UIDir, "index.html"))
}
