package trakt

import (
	"context"
	"log/slog"
	"path/filepath"
	"regexp"
	"sync"
)

// Profiles holds one Trakt account per app profile other than the main one,
// each with its own sign-in, rows, progress and playing reports, kept in
// <data>/trakt/profile-<name>.json. A profile's account starts the first time
// a TV asks for it.
type Profiles struct {
	ctx                       context.Context
	id, secret, data, version string
	log                       *slog.Logger

	mu sync.Mutex
	m  map[string]*Trakt
}

var profileRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// NewProfiles returns nil when no client id is set, like New.
func NewProfiles(ctx context.Context, clientID, secret, dataDir, version string, log *slog.Logger) *Profiles {
	if clientID == "" {
		return nil
	}
	return &Profiles{ctx: ctx, id: clientID, secret: secret, data: dataDir, version: version, log: log, m: map[string]*Trakt{}}
}

// Get returns the profile's account, or nil for a name that is not
// lower-case letters, digits and dashes.
func (p *Profiles) Get(name string) *Trakt {
	if p == nil || !profileRE.MatchString(name) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if t := p.m[name]; t != nil {
		return t
	}
	t := New(p.id, p.secret, p.data, p.version, p.log.With("profile", name))
	t.file = filepath.Join(p.data, "trakt", "profile-"+name+".json")
	t.tok = nil
	t.loadToken()
	p.m[name] = t
	go t.Probe(p.ctx)
	go t.Watch(p.ctx)
	go t.Playing(p.ctx)
	return t
}
