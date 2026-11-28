// Package settings keeps the values set on the admin page in
// <data>/settings.json (mode 0600). They are environment variable names and
// values, and they win over the container's environment, so every setting is
// read in one place (config.Load) whichever way it was set. A save restarts
// the server in place (Restart) so each part starts with the new values.
package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Keys are the variables the admin page may set; Secret ones are never sent back.
var Keys = map[string]bool{ // name -> secret
	"JELLYFIN_URL":        false,
	"JELLYFIN_API_KEY":    true,
	"TMDB_TOKEN":          true,
	"OMDB_KEY":            true,
	"RADARR_URL":          false,
	"RADARR_API_KEY":      true,
	"TRAKT_CLIENT_ID":     true,
	"TRAKT_CLIENT_SECRET": true,
	"SCRUB_STREAMS":       false,
	"SCRUB_FINE":          false,
}

// Store is the file and the environment under it.
type Store struct {
	mu   sync.Mutex
	path string
	vals map[string]string
	env  func(string) string
}

// Open reads <dataDir>/settings.json; a missing or broken file is empty.
func Open(dataDir string, env func(string) string) *Store {
	s := &Store{path: filepath.Join(dataDir, "settings.json"), vals: map[string]string{}, env: env}
	if b, err := os.ReadFile(s.path); err == nil {
		_ = json.Unmarshal(b, &s.vals)
	}
	for k := range s.vals {
		if _, ok := Keys[k]; !ok {
			delete(s.vals, k)
		}
	}
	return s
}

// Getenv is the page's value, else the environment's.
func (s *Store) Getenv(k string) string {
	s.mu.Lock()
	v, ok := s.vals[k]
	s.mu.Unlock()
	if ok {
		return v
	}
	return s.env(k)
}

// Source says where k's value comes from: "page", "env" or "".
func (s *Store) Source(k string) string {
	s.mu.Lock()
	_, ok := s.vals[k]
	s.mu.Unlock()
	switch {
	case ok:
		return "page"
	case strings.TrimSpace(s.env(k)) != "":
		return "env"
	}
	return ""
}

// Set saves the given values; an empty value removes the page's value, so the
// environment's (if any) applies again.
func (s *Store) Set(vals map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range vals {
		if _, ok := Keys[k]; !ok {
			continue
		}
		if v = strings.TrimSpace(v); v == "" {
			delete(s.vals, k)
		} else {
			s.vals[k] = v
		}
	}
	b, err := json.MarshalIndent(s.vals, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Restart replaces the running server with a fresh copy of itself, after a
// short pause so the answer to the request that asked for it gets out. The
// process keeps its PID, so the container does not stop.
func Restart() {
	go func() {
		time.Sleep(500 * time.Millisecond)
		exe, err := os.Executable()
		if err != nil {
			os.Exit(0) // the container's restart policy brings it back
		}
		_ = syscall.Exec(exe, os.Args, os.Environ())
		os.Exit(0)
	}()
}
