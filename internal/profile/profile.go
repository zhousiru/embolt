// Package profile keeps one viewer's Emby user data on local disk: resume
// points, played marks, favorites, likes and preferences. Several Embolt
// deployments can then share one server account and still each keep their
// own history.
//
// Entries are keyed by the server's item IDs, which only that server
// understands, so each entry also keeps the item's identity: names, numbers
// and provider IDs that hold on any server. When the server changes, or an
// item leaves it, its entries become unbound; see rebind.go.
package profile

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"slices"
	"sync"
	"time"
)

// Emby's resume rules, at its defaults: a position before 5% of the
// runtime keeps no resume point; one after 90%, or within a second of the
// end, marks the item played; and an item under 5 minutes long is played
// rather than resumed.
const (
	minResume   = 0.05
	maxResume   = 0.90
	minDuration = 300 * ticksPerSecond
	endSlack    = ticksPerSecond

	ticksPerSecond = 10_000_000

	metaCap   = 50000
	saveEvery = 10 * time.Second

	fileVersion = 2
)

// Entry is one item's user data, plus what is known about the item.
type Entry struct {
	Hidden     bool      `json:"hidden,omitempty"`
	Position   int64     `json:"pos,omitempty"` // ticks
	Played     bool      `json:"played,omitempty"`
	PlayCount  int       `json:"plays,omitempty"`
	Favorite   bool      `json:"fav,omitempty"`
	Likes      *bool     `json:"likes,omitempty"`
	LastPlayed time.Time `json:"last,omitzero"`
	Meta
}

// Meta is what an item's DTO says about it: what its user data depends on,
// and what identifies it beyond the server's IDs.
type Meta struct {
	Type    string `json:"type,omitempty"`
	Folder  bool   `json:"folder,omitempty"`
	Runtime int64  `json:"runtime,omitempty"` // ticks
	Series  string `json:"series,omitempty"`  // the server's ID of its series
	Season  string `json:"season,omitempty"`  // the server's ID of its season
	Identity
	Checked time.Time `json:"checked,omitzero"` // last found on the server under its ID
}

// resumable reports whether the item keeps a resume point: music does not.
func (m Meta) resumable() bool { return m.Type != "Audio" }

func (e *Entry) empty() bool {
	return e.LastPlayed.IsZero() && !e.Hidden && e.Position == 0 && !e.Played && e.PlayCount == 0 && !e.Favorite && e.Likes == nil
}

// merge takes o's known fields over m's.
func (m *Meta) merge(o Meta) {
	m.Type = cmp.Or(o.Type, m.Type)
	m.Folder = m.Folder || o.Folder
	m.Runtime = cmp.Or(o.Runtime, m.Runtime)
	m.Series = cmp.Or(o.Series, m.Series)
	m.Season = cmp.Or(o.Season, m.Season)
	m.Identity.merge(o.Identity)
	if o.Checked.After(m.Checked) {
		m.Checked = o.Checked
	}
}

func (m Meta) equal(o Meta) bool {
	return m.Type == o.Type && m.Folder == o.Folder && m.Runtime == o.Runtime && m.Series == o.Series &&
		m.Season == o.Season && m.Identity.equal(o.Identity) && m.Checked.Equal(o.Checked)
}

// Store holds the profile and saves it to one JSON file.
type Store struct {
	path string

	mu      sync.Mutex
	server  string            // the server whose IDs key items, parents and configs
	items   map[string]*Entry // by item ID; only entries with user data
	parents map[string]Meta   // series and seasons that entries name, without entries of their own
	meta    map[string]Meta   // learned from DTOs, for items without an entry yet
	prefs   map[string]json.RawMessage
	configs map[string]json.RawMessage
	lost    lost // what no longer matches the server, until rebound
	dirty   bool
}

// lost holds what the server's IDs no longer name, by the IDs it had.
type lost struct {
	items   map[string]*Unbound
	parents map[string]Meta
	configs map[string]json.RawMessage
	changed time.Time // when the server last changed
}

type file struct {
	Version        int                        `json:"version"`
	Server         string                     `json:"server,omitempty"`
	ServerChanged  time.Time                  `json:"serverChanged,omitzero"`
	Items          map[string]*Entry          `json:"items"`
	Parents        map[string]Meta            `json:"parents,omitempty"`
	Prefs          map[string]json.RawMessage `json:"prefs,omitempty"`   // display preferences by ID and client
	Configs        map[string]json.RawMessage `json:"configs,omitempty"` // user configuration by user ID
	Unbound        map[string]*Unbound        `json:"unbound,omitempty"`
	UnboundParents map[string]Meta            `json:"unboundParents,omitempty"`
	UnboundConfigs map[string]json.RawMessage `json:"unboundConfigs,omitempty"`
}

// Open loads the profile at path; a missing file is an empty profile.
// An empty path keeps it in memory only.
func Open(path string) (*Store, error) {
	s := &Store{path: path, items: map[string]*Entry{}, parents: map[string]Meta{}, meta: map[string]Meta{},
		prefs: map[string]json.RawMessage{}, configs: map[string]json.RawMessage{},
		lost: lost{items: map[string]*Unbound{}, parents: map[string]Meta{}, configs: map[string]json.RawMessage{}}}
	if path == "" {
		return s, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	if f.Version > fileVersion {
		return nil, fmt.Errorf("%s: version %d is newer than this Embolt reads (%d)", path, f.Version, fileVersion)
	}
	s.server, s.lost.changed = f.Server, f.ServerChanged
	maps.Copy(s.items, f.Items)
	maps.Copy(s.parents, f.Parents)
	maps.Copy(s.prefs, f.Prefs)
	maps.Copy(s.configs, f.Configs)
	maps.Copy(s.lost.items, f.Unbound)
	maps.Copy(s.lost.parents, f.UnboundParents)
	maps.Copy(s.lost.configs, f.UnboundConfigs)
	return s, nil
}

// Persist saves the profile every 10 s while it changes, and once more when
// ctx ends.
func (s *Store) Persist(ctx context.Context) {
	tick := time.NewTicker(saveEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
		if err := s.Save(); err != nil {
			slog.Error("could not save the profile", "err", err)
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// Save writes the profile if it changed since the last save.
func (s *Store) Save() error {
	s.mu.Lock()
	if !s.dirty || s.path == "" {
		s.mu.Unlock()
		return nil
	}
	s.tidy()
	raw, err := json.Marshal(file{
		Version: fileVersion, Server: s.server, ServerChanged: s.lost.changed,
		Items: s.items, Parents: s.parents, Prefs: s.prefs, Configs: s.configs,
		Unbound: s.lost.items, UnboundParents: s.lost.parents, UnboundConfigs: s.lost.configs,
	})
	s.dirty = false
	s.mu.Unlock()
	defer func() {
		if err != nil {
			s.mu.Lock()
			s.dirty = true
			s.mu.Unlock()
		}
	}()
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err = os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	err = os.Rename(tmp, s.path)
	return err
}

// Learn records what an item is, from a DTO the server sent.
func (s *Store) Learn(id string, m Meta) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.learn(id, m)
}

func (s *Store) learn(id string, m Meta) {
	if e, ok := s.items[id]; ok {
		before := e.Meta
		e.Meta.merge(m)
		s.dirty = s.dirty || !e.Meta.equal(before)
		return
	}
	if p, ok := s.parents[id]; ok {
		before := p
		p.merge(m)
		s.parents[id] = p
		s.dirty = s.dirty || !p.equal(before)
		return
	}
	old := s.meta[id]
	old.merge(m)
	if len(s.meta) > metaCap {
		clear(s.meta)
	}
	s.meta[id] = old
}

// Get returns an item's entry; an item without one has no user data.
func (s *Store) Get(id string) Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.get(id)
}

func (s *Store) get(id string) Entry {
	if e, ok := s.items[id]; ok {
		return *e
	}
	if p, ok := s.parents[id]; ok {
		return Entry{Meta: p}
	}
	return Entry{Meta: s.meta[id]}
}

// Update applies f to an item's entry and returns the result.
func (s *Store) Update(id string, f func(*Entry)) Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.update(id, f)
}

func (s *Store) update(id string, f func(*Entry)) Entry {
	e := s.get(id)
	f(&e)
	_, had := s.items[id]
	switch {
	case !e.empty():
		s.items[id] = &e
		delete(s.parents, id)
		if !had {
			s.keepParents(e.Meta)
		}
	case had && s.named(id):
		delete(s.items, id)
		s.parents[id] = e.Meta
	default:
		delete(s.items, id)
		s.meta[id] = e.Meta
	}
	s.dirty = true
	return e
}

// keepParents keeps what is known of the series and season an entry names,
// so the entry can be identified on another server.
func (s *Store) keepParents(m Meta) {
	for _, p := range []string{m.Series, m.Season} {
		if _, ok := s.items[p]; p == "" || ok {
			continue
		}
		if _, ok := s.parents[p]; !ok {
			s.parents[p] = s.meta[p]
		}
	}
}

// named reports whether an entry names id as its series or season.
func (s *Store) named(id string) bool {
	for _, e := range s.items {
		if e.Series == id || e.Season == id {
			return true
		}
	}
	return false
}

// tidy keeps parents exactly the series and seasons that entries name and
// that have no entries of their own, and drops what unbound entries no
// longer name.
func (s *Store) tidy() {
	keep := map[string]bool{}
	for _, e := range s.items {
		for _, p := range []string{e.Series, e.Season} {
			if _, ok := s.items[p]; p != "" && !ok {
				keep[p] = true
				if _, ok := s.parents[p]; !ok {
					s.parents[p] = s.meta[p]
				}
			}
		}
	}
	for id, m := range s.parents {
		if !keep[id] {
			delete(s.parents, id)
			s.meta[id] = m
		}
	}
	keep = map[string]bool{}
	for _, u := range s.lost.items {
		keep[u.Series], keep[u.Season] = true, true
	}
	maps.DeleteFunc(s.lost.parents, func(id string, _ Meta) bool { return !keep[id] })
}

// Started records that playback began: every start counts as a play.
func (s *Store) Started(id string, now time.Time) Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.update(cmp.Or(s.get(id).Series, id), func(e *Entry) { e.Hidden = false })
	return s.update(id, func(e *Entry) {
		e.PlayCount++
		e.LastPlayed = now
		if !e.resumable() {
			e.Played = true
		}
	})
}

// Progress records a position a player reported while playing. Without
// the runtime, which Embolt may not have seen yet, the position is kept as
// it is.
func (s *Store) Progress(id string, pos int64, now time.Time) Entry {
	return s.Update(id, func(e *Entry) {
		e.seen(now)
		if e.Runtime > 0 {
			e.playState(pos)
		} else if e.resumable() {
			e.Position = pos
		}
	})
}

// Stopped records where playback stopped. A player that reports no
// position is taken to have played to the end.
func (s *Store) Stopped(id string, pos *int64, now time.Time) Entry {
	return s.Update(id, func(e *Entry) {
		e.seen(now)
		if pos != nil {
			e.playState(*pos)
			return
		}
		e.PlayCount++
		e.Played, e.Position = true, 0
	})
}

// seen dates a play whose start Embolt missed, so it still sorts as recent.
func (e *Entry) seen(now time.Time) {
	if e.LastPlayed.IsZero() {
		e.LastPlayed = now
	}
}

// playState applies Emby's resume rules to a reported position. An item of
// unknown runtime is taken to have played to the end.
func (e *Entry) playState(pos int64) {
	switch {
	case e.Runtime <= 0:
		e.Played, pos = true, 0
	case pos <= 0:
		pos = 0
	case float64(pos) < minResume*float64(e.Runtime):
		pos = 0
	case float64(pos) > maxResume*float64(e.Runtime), pos >= e.Runtime-endSlack, e.Runtime < minDuration:
		e.Played, pos = true, 0
	}
	if !e.resumable() {
		pos = 0
	}
	e.Position = pos
}

// MarkPlayed marks an item played. A date counts as one more play and
// becomes the last played date; without one, the last played date stays.
func (s *Store) MarkPlayed(id string, at time.Time) Entry {
	return s.Update(id, func(e *Entry) {
		if !at.IsZero() {
			e.PlayCount++
			e.LastPlayed = at
		}
		e.PlayCount = max(e.PlayCount, 1)
		e.Played, e.Position = true, 0
		e.seen(time.Now())
	})
}

// MarkUnplayed clears an item's played mark and resume point, and the
// played mark of the season and series that hold it.
func (s *Store) MarkUnplayed(id string) Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.update(id, func(e *Entry) {
		e.Played, e.Position, e.PlayCount, e.LastPlayed = false, 0, 0, time.Time{}
	})
	for _, parent := range []string{e.Season, e.Series} {
		if p, ok := s.items[parent]; ok && p.Played {
			s.update(parent, func(p *Entry) { p.Played = false })
		}
	}
	return e
}

// IDs lists the items whose entries satisfy keep, most recently played
// first, at most limit of them.
func (s *Store) IDs(keep func(Entry) bool, limit int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, e := range s.items {
		if keep(*e) {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(s.items[b].LastPlayed.Compare(s.items[a].LastPlayed), cmp.Compare(a, b))
	})
	return ids[:min(len(ids), limit)]
}

// Resumable is an item with a resume point.
func Resumable(e Entry) bool { return e.Position > 0 }

// Series lists the series with an episode played or in progress, most
// recently watched first.
func (s *Store) Series() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	last := map[string]time.Time{}
	for _, e := range s.items {
		if e.Series != "" && (e.Played || e.Position > 0) && e.LastPlayed.After(last[e.Series]) {
			last[e.Series] = e.LastPlayed
		}
	}
	ids := slices.Collect(maps.Keys(last))
	slices.SortFunc(ids, func(a, b string) int { return cmp.Or(last[b].Compare(last[a]), cmp.Compare(a, b)) })
	return ids
}

// Pref returns display preferences saved under key.
func (s *Store) Pref(key string) (json.RawMessage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok := s.prefs[key]
	return raw, ok
}

func (s *Store) SetPref(key string, raw json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prefs[key] = raw
	s.dirty = true
}

// Config returns a user's configuration, if a player saved one here.
func (s *Store) Config(user string) json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configs[user]
}

func (s *Store) SetConfig(user string, raw json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configs[user] = raw
	s.dirty = true
}

// SetHidden hides a series (or a standalone item) without deleting progress.
func (s *Store) SetHidden(id string, hidden bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.update(cmp.Or(s.get(id).Series, id), func(e *Entry) { e.Hidden = hidden })
}

func (s *Store) Hidden(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.get(cmp.Or(s.get(id).Series, id)).Hidden
}
