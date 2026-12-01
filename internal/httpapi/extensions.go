package httpapi

import "net/http"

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
