package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Jellyfin plugin catalog: GET /jellyfin/{name} serves manifest.json and the
// plugin zips it points at, byte for byte, from <SERVER_DATA>/jellyfin-plugins.
// Jellyfin shows a plugin's developer only for plugins installed from a
// catalog, so Fast Trickplay is listed here. Open without a token, like
// /healthz: Jellyfin fetches it with no way to send one, and it holds nothing
// private.

var pluginFileRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}\.(json|zip)$`)

func (s *server) pluginFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !pluginFileRE.MatchString(name) || strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(s.Config.Data, "jellyfin-plugins", name))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	if strings.HasSuffix(name, ".json") {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Content-Type", "application/zip")
	}
	http.ServeContent(w, r, name, st.ModTime(), f)
}
