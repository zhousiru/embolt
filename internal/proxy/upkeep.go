package proxy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zhousiru/embolt/internal/profile"
	"github.com/zhousiru/embolt/internal/view"
)

// Upkeep keeps the local profile bound to the server's IDs. It checks that
// the server still has each entry's item, unbinds the entries it lacks, and
// looks for their items again by identity. It needs a player's credentials,
// so it runs on the back of a player's request, borrowing them for as long
// as that run lasts; Embolt keeps no credential.

const (
	upkeepGap     = 10 * time.Minute // after a run that had work
	upkeepIdle    = time.Minute      // after a look that found none
	upkeepTimeout = 10 * time.Minute
	upkeepPace    = 200 * time.Millisecond // between the run's requests

	serverEvery = 10 * time.Minute // the server's ID is read this often
	checkEvery  = 24 * time.Hour   // each entry's ID is confirmed this often
	retryEvery  = 6 * time.Hour    // an unbound entry is searched for again this often

	checkBatch  = 50  // IDs per check request
	goneSamples = 3   // missing IDs that, all gone, stand for the rest
	goneChecks  = 100 // missing IDs asked for one by one in a run
	searchLimit = "50"
)

var (
	reSystemInfo = regexp.MustCompile(`(?i)^(?:/emby)?/system/info(?:/public)?$`)
	reUserPath   = regexp.MustCompile(`(?i)^(?:/emby)?/users/([0-9a-z-]+)(?:/|$)`)
)

// notUsers are path words that are not user IDs.
var notUsers = []string{"authenticatebyname", "public", "new", "forgotpassword", "me"}

type upkeep struct {
	mu      sync.Mutex
	running bool
	next    time.Time // no run starts before
	server  time.Time // the server's ID last read
	user    string    // the user ID players last named
	last    *view.ProfileRun
}

// tend starts an upkeep run with r's credentials when one is due. It never
// delays r.
func (s *Server) tend(r *http.Request) {
	u := &s.upkeep
	now := time.Now()
	user := userOf(r)
	u.mu.Lock()
	defer u.mu.Unlock()
	if user != "" {
		u.user = user
	}
	if u.running || now.Before(u.next) || u.user == "" || !hasCredentials(r) {
		return
	}
	u.running, u.next = true, now.Add(upkeepIdle)
	go s.runUpkeep(borrow(r), u.user)
}

// userOf is the user a player's request names in its path or query.
func userOf(r *http.Request) string {
	id := r.URL.Query().Get("UserId")
	if m := reUserPath.FindStringSubmatch(r.URL.Path); m != nil {
		id = m[1]
	}
	if id == "" || slices.Contains(notUsers, strings.ToLower(id)) {
		return ""
	}
	return itemID(id)
}

func hasCredentials(r *http.Request) bool {
	h := r.Header
	if h.Get("X-Emby-Token") != "" || h.Get("X-MediaBrowser-Token") != "" {
		return true
	}
	for _, k := range []string{"X-Emby-Authorization", "Authorization"} {
		if strings.Contains(strings.ToLower(h.Get(k)), "token=") {
			return true
		}
	}
	for k := range authQuery(r) {
		if lk := strings.ToLower(k); lk == "api_key" || lk == "x-emby-token" {
			return true
		}
	}
	return false
}

// borrow copies what a request from r's player needs: its headers and the
// credentials in its query, without r's context or body.
func borrow(r *http.Request) *http.Request {
	b := &http.Request{Method: http.MethodGet, Header: r.Header.Clone(), URL: &url.URL{RawQuery: authQuery(r).Encode()}}
	return b.WithContext(context.Background())
}

func (s *Server) runUpkeep(r *http.Request, user string) {
	ctx, cancel := context.WithTimeout(context.Background(), upkeepTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	run := &view.ProfileRun{Started: time.Now()}
	worked, err := s.upkeepOnce(r, user, run)
	run.Finished = time.Now()
	if err != nil {
		run.Error = err.Error()
	}

	u := &s.upkeep
	u.mu.Lock()
	defer u.mu.Unlock()
	u.running = false
	if !worked {
		return
	}
	u.last, u.next = run, run.Finished.Add(upkeepGap)
	if err != nil {
		slog.Warn("profile upkeep failed", "err", run.Error, "checked", run.Checked, "rebound", run.Rebound)
		return
	}
	slog.Info("profile upkeep", "checked", run.Checked, "unbound", run.Unbound, "rebound", run.Rebound, "unresolved", run.Unresolved)
}

// upkeepOnce reads the server's ID when due, then checks the entries due
// and searches for the unbound ones. It reports whether it had such work.
func (s *Server) upkeepOnce(r *http.Request, user string, run *view.ProfileRun) (bool, error) {
	now := time.Now()
	s.upkeep.mu.Lock()
	readServer := now.Sub(s.upkeep.server) >= serverEvery
	s.upkeep.mu.Unlock()
	if readServer {
		id, err := s.serverID(r)
		if err != nil {
			return false, nil // the next look tries again
		}
		s.serverSeen(id)
		s.upkeep.mu.Lock()
		s.upkeep.server = now
		s.upkeep.mu.Unlock()
	}
	s.profile.AdoptConfig(user)
	due := s.profile.Due(now, checkEvery)
	lost := s.profile.Lost(now, retryEvery)
	if len(due) == 0 && len(lost) == 0 {
		return false, nil
	}
	if err := s.check(r, user, due, run); err != nil {
		return true, err
	}
	return true, s.search(r, user, s.profile.Lost(now, retryEvery), run)
}

// serverID reads the server's ID from its public system info.
func (s *Server) serverID(r *http.Request) (string, error) {
	v, err := s.get(r, "/emby/System/Info/Public", url.Values{})
	if err != nil {
		return "", err
	}
	m, _ := v.(map[string]any)
	if id := str(m["Id"]); id != "" {
		return strings.ToLower(id), nil
	}
	return "", errors.New("the server's system info has no Id")
}

// serverSeen records the server's ID; a new one has every entry checked at
// the next upkeep.
func (s *Server) serverSeen(id string) {
	if s.profile.SetServer(id, time.Now()) {
		slog.Warn("profile server changed; checking every entry")
		s.upkeep.mu.Lock()
		s.upkeep.next = time.Time{}
		s.upkeep.mu.Unlock()
	}
}

// systemInfo learns the server's ID from system info a player asked for.
func (s *Server) systemInfo(resp *http.Response) error {
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != "" {
		return nil
	}
	raw, ok, err := peek(resp, maxBody)
	if !ok {
		return err
	}
	var info struct{ Id string }
	if json.Unmarshal(raw, &info) == nil && info.Id != "" {
		s.serverSeen(strings.ToLower(info.Id))
	}
	return nil
}

// check asks the server for the due IDs, a batch at a time, which also
// refreshes what Embolt knows of each. An entry the batch leaves out is
// unbound only once the server answers 404 for it alone: a batch that comes
// back short is not proof.
func (s *Server) check(r *http.Request, user string, ids []string, run *view.ProfileRun) error {
	var found, missing []string
	for batch := range slices.Chunk(ids, checkBatch) {
		q := authQuery(r)
		q.Set("Ids", strings.Join(batch, ","))
		q.Set("Fields", "ProviderIds,ProductionYear")
		q.Set("EnableImages", "false")
		q.Set("EnableUserData", "false")
		v, err := s.paced(r, "/emby/Users/"+url.PathEscape(user)+"/Items", q)
		if err != nil {
			return err
		}
		got := map[string]bool{}
		for _, it := range items(v) {
			got[itemID(str(it["Id"]))] = true
		}
		for _, id := range batch {
			if got[id] {
				found = append(found, id)
			} else {
				missing = append(missing, id)
			}
		}
	}
	now := time.Now()
	s.profile.Confirm(found, now)
	run.Checked += len(found)
	// Ask for missing IDs one by one. When the first few are all gone, the
	// server has dropped them wholesale, as a new server does.
	var exists, gone []string
	for i, id := range missing {
		if i == goneSamples && len(exists) == 0 {
			gone = append(gone, missing[i:]...)
			break
		}
		if i == goneChecks {
			break // the rest stay due for the next run
		}
		_, err := s.paced(r, "/emby/Users/"+url.PathEscape(user)+"/Items/"+url.PathEscape(id), authQuery(r))
		switch {
		case err == nil:
			exists = append(exists, id)
		case notFound(err):
			gone = append(gone, id)
		default:
			return err
		}
	}
	s.profile.Confirm(exists, now)
	run.Checked += len(exists)
	run.Unbound += s.profile.Unbind(gone, "no longer on the server")
	s.profile.Confirm(gone, now) // the series and seasons among them
	return nil
}

// search looks for each unbound entry's item on the server by its identity,
// and rebinds the entries it finds.
func (s *Server) search(r *http.Request, user string, lost []profile.Lost, run *view.ProfileRun) error {
	f := &finder{s: s, r: r, user: user, series: map[string]found{}, episodes: map[string][]profile.Candidate{}, seasons: map[string][]profile.Candidate{}}
	var rebound []profile.Rebound
	parents := map[string]string{}
	failed := map[string]string{}
	var err error
	for _, l := range lost {
		var c profile.Candidate
		var why string
		c, why, err = f.find(l)
		if err != nil {
			break
		}
		if why != "" {
			failed[l.ID] = why
			continue
		}
		rebound = append(rebound, profile.Rebound{Old: l.ID, New: c.ID, Meta: c.Meta})
		if l.Series != "" && c.Series != "" {
			parents[l.Series] = c.Series
		}
		if l.Season != "" && c.Season != "" {
			parents[l.Season] = c.Season
		}
		if l.Type == "Series" || l.Type == "Season" {
			parents[l.ID] = c.ID
		}
		slog.Info("profile entry rebound", "item", describeEntry(l.Meta), "from", l.ID, "to", c.ID)
	}
	s.profile.Rebind(rebound, parents, failed, time.Now())
	run.Rebound += len(rebound)
	run.Unresolved += len(failed)
	return err
}

// describeEntry names an entry for the log.
func describeEntry(m profile.Meta) string {
	name := cmp.Or(m.Name, "an untitled "+strings.ToLower(cmp.Or(m.Type, "item")))
	if m.Type == "Episode" && m.SeasonNo != nil && m.EpisodeNo != nil {
		return fmt.Sprintf("%s S%02dE%02d %s", m.SeriesName, *m.SeasonNo, *m.EpisodeNo, name)
	}
	if m.Year > 0 {
		return fmt.Sprintf("%s (%d)", name, m.Year)
	}
	return name
}

// finder finds the items of unbound entries on the server, remembering the
// series it found and their episodes for the rest of the run.
type finder struct {
	s        *Server
	r        *http.Request
	user     string
	series   map[string]found // by the old series ID, or "name:" and the series name
	episodes map[string][]profile.Candidate
	seasons  map[string][]profile.Candidate
}

type found struct {
	c   profile.Candidate
	why string
}

func (f *finder) find(l profile.Lost) (profile.Candidate, string, error) {
	switch l.Type {
	case "Episode", "Season":
		sc, why, err := f.seriesOf(l)
		if err != nil || why != "" {
			return profile.Candidate{}, why, err
		}
		series := sc.ID
		var cands []profile.Candidate
		if l.Type == "Episode" {
			cands, err = f.list(f.episodes, series, "/emby/Shows/"+url.PathEscape(series)+"/Episodes")
		} else {
			cands, err = f.list(f.seasons, series, "/emby/Shows/"+url.PathEscape(series)+"/Seasons")
		}
		if err != nil {
			return profile.Candidate{}, "", err
		}
		return f.match(l.Meta, cands)
	case "Series":
		return f.findSeries(l.ID, l.Meta)
	default:
		cands, err := f.search(l.Meta, l.Type)
		if err != nil {
			return profile.Candidate{}, "", err
		}
		return f.match(l.Meta, cands)
	}
}

// match is profile.Match, asking for the item's details when only the
// runtime disagrees: a server may list every version with the item's
// runtime, and give each its own only in the details.
func (f *finder) match(want profile.Meta, cands []profile.Candidate) (profile.Candidate, string, error) {
	c, why := profile.Match(want, cands)
	if why != "runtime differs" {
		return c, why, nil
	}
	loose := want
	loose.Runtime = 0
	if c, why = profile.Match(loose, cands); why != "" {
		return c, why, nil
	}
	v, err := f.s.paced(f.r, "/emby/Users/"+url.PathEscape(f.user)+"/Items/"+url.PathEscape(c.ID), authQuery(f.r))
	if err != nil {
		return profile.Candidate{}, "", err
	}
	m, _ := v.(map[string]any)
	detail := candidate(m)
	detail.Runtimes = append(detail.Runtimes, c.Runtimes...)
	c, why = profile.Match(want, []profile.Candidate{detail})
	return c, why, nil
}

// seriesOf finds the series of an unbound episode or season.
func (f *finder) seriesOf(l profile.Lost) (profile.Candidate, string, error) {
	m := l.SeriesMeta
	m.Type = "Series"
	if !m.Known() {
		m.Name = l.SeriesName
	}
	c, why, err := f.findSeries(l.Series, m)
	if why != "" {
		why = "series: " + why
	}
	return c, why, err
}

func (f *finder) findSeries(old string, m profile.Meta) (profile.Candidate, string, error) {
	key := cmp.Or(old, "name:"+m.Name)
	if r, ok := f.series[key]; ok {
		return r.c, r.why, nil
	}
	cands, err := f.search(m, "Series")
	if err != nil {
		return profile.Candidate{}, "", err
	}
	c, why := profile.Match(m, cands)
	f.series[key] = found{c, why}
	return c, why, nil
}

// search asks the server for items of a type by m's provider IDs, then by
// name unless the provider IDs already found exactly one.
func (f *finder) search(m profile.Meta, typ string) ([]profile.Candidate, error) {
	var cands []profile.Candidate
	ask := func(key, val string) error {
		q := authQuery(f.r)
		q.Set(key, val)
		q.Set("Recursive", "true")
		q.Set("Fields", "ProviderIds,ProductionYear,MediaSources")
		q.Set("EnableImages", "false")
		q.Set("EnableUserData", "false")
		q.Set("Limit", searchLimit)
		if typ != "" {
			q.Set("IncludeItemTypes", typ)
		}
		v, err := f.s.paced(f.r, "/emby/Users/"+url.PathEscape(f.user)+"/Items", q)
		if err != nil {
			return err
		}
		for _, it := range items(v) {
			c := candidate(it)
			if !slices.ContainsFunc(cands, func(o profile.Candidate) bool { return o.ID == c.ID }) {
				cands = append(cands, c)
			}
		}
		return nil
	}
	if m.IDs.Any() {
		if err := ask("AnyProviderIdEquals", m.IDs.Query()); err != nil {
			return nil, err
		}
		if c, why := profile.Match(m, cands); why == "" && c.IDs.Any() {
			return cands, nil
		}
	}
	if m.Name != "" {
		if err := ask("SearchTerm", m.Name); err != nil {
			return nil, err
		}
	}
	return cands, nil
}

// list asks once per run for a series' episodes or seasons.
func (f *finder) list(cache map[string][]profile.Candidate, series, path string) ([]profile.Candidate, error) {
	if cands, ok := cache[series]; ok {
		return cands, nil
	}
	q := authQuery(f.r)
	q.Set("UserId", f.user)
	q.Set("Fields", "ProviderIds,MediaSources")
	q.Set("EnableImages", "false")
	q.Set("EnableUserData", "false")
	v, err := f.s.paced(f.r, path, q)
	if notFound(err) {
		v, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cands []profile.Candidate
	for _, it := range items(v) {
		cands = append(cands, candidate(it))
	}
	cache[series] = cands
	return cands, nil
}

// candidate is an item the server listed, with the runtime of each version.
func candidate(it map[string]any) profile.Candidate {
	c := profile.Candidate{ID: itemID(str(it["Id"])), Meta: metaOf(it)}
	if c.Runtime > 0 {
		c.Runtimes = append(c.Runtimes, c.Runtime)
	}
	sources, _ := it["MediaSources"].([]any)
	for _, ms := range sources {
		m, _ := ms.(map[string]any)
		if t := ticks(str(m["RunTimeTicks"])); t != nil && *t > 0 && !slices.Contains(c.Runtimes, *t) {
			c.Runtimes = append(c.Runtimes, *t)
		}
	}
	return c
}

// paced is get after a pause, so upkeep stays a trickle next to browsing.
func (s *Server) paced(r *http.Request, path string, q url.Values) (any, error) {
	select {
	case <-time.After(upkeepPace):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	return s.get(r, path, q)
}

func notFound(err error) bool {
	var se *statusError
	return errors.As(err, &se) && se.code == http.StatusNotFound
}

// Profile shows the local profile in the pane.
func (s *Server) Profile() view.Profile {
	v := view.Profile{Local: s.local(), Unbound: []view.UnboundItem{}}
	if !v.Local {
		return v
	}
	sum := s.profile.Summary()
	v.Entries, v.Named, v.ServerChanged, v.LostConfigs = sum.Entries, sum.Named, sum.ServerChanged, sum.LostConfigs
	for _, l := range sum.Unbound {
		it := view.UnboundItem{
			Type: l.Type, Name: l.Name, SeriesName: cmp.Or(l.SeriesName, l.SeriesMeta.Name), Year: l.Year,
			Season: l.SeasonNo, Episode: l.EpisodeNo, LastPlayed: l.LastPlayed,
			Played: l.Played, Resume: l.Position > 0, Favorite: l.Favorite, Why: l.Why, Tried: l.Tried,
		}
		v.Unbound = append(v.Unbound, it)
	}
	s.upkeep.mu.Lock()
	if s.upkeep.last != nil {
		run := *s.upkeep.last
		v.Run = &run
	}
	v.Running = s.upkeep.running
	s.upkeep.mu.Unlock()
	return v
}
