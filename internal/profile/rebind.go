package profile

import (
	"cmp"
	"maps"
	"slices"
	"time"
)

// An entry is bound while the server knows its ID. Embolt checks each one
// now and then (Due, Confirm); one the server no longer has becomes
// unbound (Unbind) and leaves the lists, keeping its user data and
// identity. Embolt then looks for the same item on the server (Lost) and
// moves the entry to its ID there (Rebind). A new server ID (SetServer)
// makes every entry due at once.

// Unbound is an entry whose ID the server no longer knows, by that ID.
type Unbound struct {
	Entry
	Server string    `json:"server,omitempty"` // the server it was bound to
	Why    string    `json:"why,omitempty"`    // why the last search left it unbound
	Tried  time.Time `json:"tried,omitzero"`
}

// Server is the ID of the server the entries are bound to; "" until seen.
func (s *Store) Server() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.server
}

// SetServer records the server's ID and reports whether it changed from
// one recorded before. A change makes every entry due for a check, and
// sets the user configurations aside for AdoptConfig.
func (s *Store) SetServer(id string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" || id == s.server {
		return false
	}
	old := s.server
	s.server, s.dirty = id, true
	if old == "" {
		return false
	}
	s.lost.changed = now
	for _, e := range s.items {
		e.Checked = time.Time{}
	}
	for p, m := range s.parents {
		m.Checked = time.Time{}
		s.parents[p] = m
	}
	maps.Copy(s.lost.configs, s.configs)
	clear(s.configs)
	return true
}

// Due lists the entries, and the series and seasons they name, not found on
// the server for as long as every, most recently played first.
func (s *Store) Due(now time.Time, every time.Duration) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tidy()
	stale := func(m Meta) bool { return now.Sub(m.Checked) >= every }
	var ids []string
	for id, e := range s.items {
		if stale(e.Meta) {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(s.items[b].LastPlayed.Compare(s.items[a].LastPlayed), cmp.Compare(a, b))
	})
	for _, id := range slices.Sorted(maps.Keys(s.parents)) {
		if stale(s.parents[id]) {
			ids = append(ids, id)
		}
	}
	return ids
}

// Confirm records that the server has these IDs, or that a parent was
// looked for: a parent the server lacks is not looked for again until due.
func (s *Store) Confirm(ids []string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if e, ok := s.items[id]; ok {
			e.Checked = now
		} else if m, ok := s.parents[id]; ok {
			m.Checked = now
			s.parents[id] = m
		}
		s.dirty = true
	}
}

// Unbind takes entries the server no longer has out of the profile's lists,
// with what is known of their series and seasons, until they are rebound.
// It reports how many it unbound: IDs without entries are skipped.
func (s *Store) Unbind(ids []string, why string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, id := range ids {
		e, ok := s.items[id]
		if !ok {
			continue
		}
		u := &Unbound{Entry: *e, Server: s.server, Why: why}
		if old, ok := s.lost.items[id]; ok {
			old.absorb(u.Entry)
			u.Entry = old.Entry
		}
		s.lost.items[id] = u
		delete(s.items, id)
		for _, p := range []string{e.Series, e.Season} {
			if m, ok := s.parents[p]; ok {
				kept := s.lost.parents[p]
				kept.merge(m)
				s.lost.parents[p] = kept
			}
		}
		s.dirty = true
		n++
	}
	return n
}

// Lost is an unbound entry, with what is known of its series and season.
type Lost struct {
	ID string
	Unbound
	SeriesMeta, SeasonMeta Meta
}

// Lost lists the unbound entries not searched for within retry, most
// recently played first.
func (s *Store) Lost(now time.Time, retry time.Duration) []Lost {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lostWhere(func(u *Unbound) bool { return u.Tried.IsZero() || now.Sub(u.Tried) >= retry })
}

func (s *Store) lostWhere(keep func(*Unbound) bool) []Lost {
	var out []Lost
	for id, u := range s.lost.items {
		if keep(u) {
			out = append(out, Lost{ID: id, Unbound: *u, SeriesMeta: s.lostParent(u.Series), SeasonMeta: s.lostParent(u.Season)})
		}
	}
	slices.SortFunc(out, func(a, b Lost) int { return cmp.Or(b.LastPlayed.Compare(a.LastPlayed), cmp.Compare(a.ID, b.ID)) })
	return out
}

// lostParent is what is known of a series or season by an old ID.
func (s *Store) lostParent(id string) Meta {
	if id == "" {
		return Meta{}
	}
	m := s.lost.parents[id]
	if u, ok := s.lost.items[id]; ok {
		m.merge(u.Meta)
	}
	return m
}

// Rebound moves an unbound entry to the ID of the same item on the server.
// Meta is what the server says of the item now, its series and season
// included.
type Rebound struct {
	Old, New string
	Meta     Meta
}

// Rebind moves found entries to their new IDs, merging each into any entry
// made there since, and records why the others were not found. parents maps
// the old IDs of series and seasons to the new, so what was known of them
// carries over.
func (s *Store) Rebind(found []Rebound, parents map[string]string, failed map[string]string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for old, id := range parents {
		if m, ok := s.lost.parents[old]; ok {
			s.learn(id, Meta{Type: m.Type, Folder: m.Folder, Identity: m.Identity})
		}
	}
	for _, r := range found {
		u, ok := s.lost.items[r.Old]
		if !ok {
			continue
		}
		e := u.Entry
		known, runtime := e.Identity, e.Runtime
		known.merge(r.Meta.Identity)
		e.Meta = r.Meta
		e.Identity, e.Runtime, e.Checked = known, cmp.Or(r.Meta.Runtime, runtime), now
		if cur, ok := s.items[r.New]; ok {
			cur.absorb(e)
		} else {
			delete(s.parents, r.New)
			s.items[r.New] = &e
			s.keepParents(e.Meta)
		}
		delete(s.lost.items, r.Old)
		s.dirty = true
	}
	for old, why := range failed {
		if u, ok := s.lost.items[old]; ok {
			u.Why, u.Tried = why, now
			s.dirty = true
		}
	}
}

// absorb merges another entry for the same item into e: the more recent
// play decides where it stands, plays add up, and a favorite stays one.
func (e *Entry) absorb(o Entry) {
	if o.LastPlayed.After(e.LastPlayed) {
		e.Position, e.Played, e.LastPlayed, e.Hidden = o.Position, o.Played, o.LastPlayed, o.Hidden
	}
	e.PlayCount += o.PlayCount
	e.Favorite = e.Favorite || o.Favorite
	if e.Likes == nil {
		e.Likes = o.Likes
	}
	identity := e.Identity
	e.Identity = o.Identity
	e.Identity.merge(identity)
}

// AdoptConfig gives user the configuration saved before the server changed,
// when there was exactly one: the viewer is the same, the user ID is not.
// The user's own, when the user ID survived the change, comes back first.
func (s *Store) AdoptConfig(user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.configs[user]; ok || user == "" {
		return
	}
	from := ""
	if _, ok := s.lost.configs[user]; ok {
		from = user
	} else if len(s.lost.configs) == 1 {
		for old := range s.lost.configs {
			from = old
		}
	}
	if from != "" {
		s.configs[user] = s.lost.configs[from]
		delete(s.lost.configs, from)
		s.dirty = true
	}
}

// Summary is what the pane shows of the profile.
type Summary struct {
	ServerChanged time.Time
	Entries       int
	Named         int // entries whose identity is known
	Unbound       []Lost
	Configs       int // user configurations saved
	LostConfigs   int // set aside when the server changed, not yet adopted
}

func (s *Store) Summary() Summary {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := Summary{ServerChanged: s.lost.changed, Entries: len(s.items), Configs: len(s.configs), LostConfigs: len(s.lost.configs)}
	for _, e := range s.items {
		if e.Known() {
			sum.Named++
		}
	}
	sum.Unbound = s.lostWhere(func(*Unbound) bool { return true })
	return sum
}
