// Package shared keeps what the household's TVs share through the server, each
// in a small JSON file in the data folder. The server only stores and returns
// these; it never calls Trakt with them.
//
//   - household.json: the Trakt app's client ID and secret, the main user's name
//     and the profiles (names and Trakt pictures). One document; the newer
//     updatedAt wins.
//   - dead-sources.json: sources marked DOWN (or cleared), by source key, for
//     every TV and profile. Marks older than a week are dropped.
//   - spots.json: each profile's spot in a film or episode, per cut, sent by a
//     TV every 5 s while it plays.
//
// The Trakt client secret sits here like the server's other keys: on a server
// meant for the home network only. It is never logged.
package shared

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	deadKeep  = 7 * 24 * time.Hour
	spotsMax  = 500 // per profile, the newest kept
	maxKeyLen = 512
)

// Store holds the three documents.
type Store struct {
	dir string
	mu  sync.Mutex

	household json.RawMessage
	dead      map[string]Mark
	spots     map[string]map[string]Spot // profile → "id#cut" → spot
}

// Mark is one source's DOWN mark (Dead) or clear, at ms since 1970.
type Mark struct {
	At   int64 `json:"at"`
	Dead bool  `json:"dead"`
}

// Spot is where a profile is in a film or episode ("tt…" or "tt…:season:episode").
type Spot struct {
	ID         string `json:"id"`
	Cut        string `json:"cut"`
	Ms         int64  `json:"ms"`
	DurationMs int64  `json:"durationMs"`
	At         int64  `json:"at"`
}

// Open reads what was kept in dir.
func Open(dir string) *Store {
	s := &Store{dir: dir, dead: map[string]Mark{}, spots: map[string]map[string]Spot{}}
	if b, err := os.ReadFile(s.file("household.json")); err == nil && json.Valid(b) {
		s.household = b
	}
	if b, err := os.ReadFile(s.file("dead-sources.json")); err == nil {
		_ = json.Unmarshal(b, &s.dead)
	}
	if b, err := os.ReadFile(s.file("spots.json")); err == nil {
		_ = json.Unmarshal(b, &s.spots)
	}
	return s
}

func (s *Store) file(name string) string { return filepath.Join(s.dir, name) }

// write saves v atomically (temp file, then rename), readable by the server only.
func (s *Store) write(name string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	tmp := s.file(name + ".tmp")
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, s.file(name))
	}
}

// Household returns the household document, or nil when none was sent yet.
func (s *Store) Household() json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.household
}

// SetHousehold keeps doc when it is newer (updatedAt) than the one held; false when it was older.
func (s *Store) SetHousehold(doc json.RawMessage) bool {
	var in struct {
		UpdatedAt int64 `json:"updatedAt"`
	}
	if json.Unmarshal(doc, &in) != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var held struct {
		UpdatedAt int64 `json:"updatedAt"`
	}
	if s.household != nil {
		_ = json.Unmarshal(s.household, &held)
	}
	if in.UpdatedAt < held.UpdatedAt {
		return false
	}
	s.household = append(json.RawMessage(nil), doc...)
	s.write("household.json", s.household)
	return true
}

// Dead returns the marks younger than a week.
func (s *Store) Dead() map[string]Mark {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropOld()
	out := make(map[string]Mark, len(s.dead))
	for k, m := range s.dead {
		out[k] = m
	}
	return out
}

func (s *Store) dropOld() {
	cut := time.Now().Add(-deadKeep).UnixMilli()
	for k, m := range s.dead {
		if m.At < cut {
			delete(s.dead, k)
		}
	}
}

// AddDead takes marks and clears; for each source the newer one wins.
func (s *Store) AddDead(in map[string]Mark) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, m := range in {
		if k == "" || len(k) > maxKeyLen {
			continue
		}
		if held, ok := s.dead[k]; !ok || held.At < m.At {
			s.dead[k] = m
		}
	}
	s.dropOld()
	s.write("dead-sources.json", s.dead)
}

// Spots returns a profile's spots, newest first.
func (s *Store) Spots(profile string) []Spot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Spot, 0, len(s.spots[profile]))
	for _, sp := range s.spots[profile] {
		out = append(out, sp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At > out[j].At })
	return out
}

// SetSpot keeps a profile's spot; Ms 0 forgets that title in every cut (finished or marked watched).
func (s *Store) SetSpot(profile string, sp Spot) {
	if sp.ID == "" || len(sp.ID) > 64 || len(sp.Cut) > 32 || len(profile) > 32 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.spots[profile]
	if m == nil {
		m = map[string]Spot{}
		s.spots[profile] = m
	}
	if sp.Ms <= 0 {
		for k, held := range m {
			if held.ID == sp.ID {
				delete(m, k)
			}
		}
	} else {
		k := sp.ID
		if sp.Cut != "" {
			k += "#" + sp.Cut
		}
		if held, ok := m[k]; !ok || held.At <= sp.At {
			m[k] = sp
		}
		if len(m) > spotsMax {
			all := make([]string, 0, len(m))
			for k := range m {
				all = append(all, k)
			}
			sort.Slice(all, func(i, j int) bool { return m[all[i]].At < m[all[j]].At })
			for _, k := range all[:len(m)-spotsMax] {
				delete(m, k)
			}
		}
	}
	// the 5 s heartbeat writes often: the file is small, and a rename keeps it whole
	s.write("spots.json", s.spots)
}
