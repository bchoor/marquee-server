package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/bchoor/marquee-server/internal/plugins"
)

// Extension host routes (internal/plugins, docs/plugins.md). Not to be confused
// with plugins.go, which serves the Jellyfin plugin catalog.

// pluginList is GET /plugins: every configured plugin and whether it is up.
// With no plugins configured it answers an empty list.
func (s *server) pluginList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, "no-store", map[string]any{"api": 1, "plugins": s.Plugins.List()})
}

// pluginCall passes /plugins/{id}/{op}/{rest...} through to the plugin, or
// answers /plugins/{id}/stremio/... as a Stremio add-on built from it.
func (s *server) pluginCall(w http.ResponseWriter, r *http.Request) {
	if s.Plugins == nil {
		s.notConfigured(w, "plugins")
		return
	}
	if r.PathValue("op") == "stremio" {
		s.Plugins.Stremio(w, r, r.PathValue("id"), r.PathValue("rest"))
		return
	}
	s.Plugins.Serve(w, r, r.PathValue("id"), r.PathValue("op"), r.PathValue("rest"))
}

// Admin routes for wasm plugins (docs/plugins.md, "Installing"): check a
// source and see what it asks for, install it, update, roll back, turn off,
// remove, and set its secrets. All behind SERVER_TOKEN like the rest of /admin.

func (s *server) adminPlugins(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, "no-store", map[string]any{"installed": s.Plugins.Entries(), "plugins": s.Plugins.List()})
}

// adminPluginCheck takes {"source": "https://...wasm" | "file:///...wasm"},
// or an uploaded file as the raw body (Content-Type application/wasm or
// application/octet-stream).
func (s *server) adminPluginCheck(w http.ResponseWriter, r *http.Request) {
	var (
		c   *plugins.Check
		err error
	)
	if ct := r.Header.Get("Content-Type"); strings.HasPrefix(ct, "application/wasm") || strings.HasPrefix(ct, "application/octet-stream") {
		b, rerr := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20))
		if rerr != nil {
			writeJSON(w, http.StatusRequestEntityTooLarge, "no-store", map[string]string{"error": "file over 64 MB"})
			return
		}
		c, err = s.Plugins.CheckBytes(r.Context(), b, "upload")
	} else {
		var in struct {
			Source string `json:"source"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in) != nil || in.Source == "" {
			writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "give a source URL or file path, or upload a file"})
			return
		}
		c, err = s.Plugins.CheckSource(r.Context(), strings.TrimSpace(in.Source))
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, "no-store", c)
}

func (s *server) adminPluginUpdateCheck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var src string
	for _, e := range s.Plugins.Entries() {
		if e.ID == id {
			src = e.Source
		}
	}
	if src == "" || src == "upload" {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "this plugin was uploaded: upload the new file instead"})
		return
	}
	c, err := s.Plugins.CheckSource(r.Context(), src)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, "no-store", c)
}

func (s *server) adminPluginInstall(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Staged     string `json:"staged"`
		Source     string `json:"source"`
		ConfirmNew bool   `json:"confirm_new"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in) != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad request"})
		return
	}
	e, err := s.Plugins.Install(r.Context(), in.Staged, in.Source, in.ConfirmNew)
	switch {
	case errors.Is(err, plugins.ErrConfirm):
		writeJSON(w, http.StatusConflict, "no-store", map[string]string{"error": err.Error()})
	case err != nil:
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusOK, "no-store", e)
	}
}

func (s *server) adminPluginRollback(w http.ResponseWriter, r *http.Request) {
	e, err := s.Plugins.Rollback(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, "no-store", e)
}

func (s *server) adminPluginEnabled(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enabled bool `json:"enabled"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&in) != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad request"})
		return
	}
	if err := s.Plugins.SetEnabled(r.PathValue("id"), in.Enabled); err != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, "no-store", map[string]bool{"enabled": in.Enabled})
}

func (s *server) adminPluginRemove(w http.ResponseWriter, r *http.Request) {
	if err := s.Plugins.Remove(r.PathValue("id"), r.URL.Query().Get("data") == "drop"); err != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, "no-store", map[string]bool{"removed": true})
}

func (s *server) adminPluginSecrets(w http.ResponseWriter, r *http.Request) {
	st, err := s.Plugins.SecretState(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, "no-store", map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, "no-store", map[string]any{"secrets": st})
}

func (s *server) adminPluginSecretSet(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Value string `json:"value"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in) != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad request"})
		return
	}
	if err := s.Plugins.SetSecret(r.PathValue("id"), r.PathValue("name"), in.Value); err != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, "no-store", map[string]bool{"saved": true})
}
