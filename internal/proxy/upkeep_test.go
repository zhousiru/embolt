package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhousiru/embolt/internal/profile"
)

// movedEmby is one library that a server swap gives new IDs: a series of
// two episodes, and a film.
type movedEmby struct {
	mu    sync.Mutex
	moved bool
}

func (f *movedEmby) move() { f.mu.Lock(); f.moved = true; f.mu.Unlock() }

func (f *movedEmby) library() (server string, all []map[string]any) {
	f.mu.Lock()
	moved := f.moved
	f.mu.Unlock()
	id := func(old, now string) string {
		if moved {
			return now
		}
		return old
	}
	series, season := id("s1", "S-NEW"), id("se1", "SE-NEW")
	ud := map[string]any{"Played": false, "PlaybackPositionTicks": 0}
	all = []map[string]any{
		{"Id": series, "Type": "Series", "IsFolder": true, "Name": "Show", "ProductionYear": 2019, "ProviderIds": map[string]any{"Tvdb": "100"}, "UserData": ud},
		{"Id": season, "Type": "Season", "IsFolder": true, "Name": "Season 1", "IndexNumber": 1, "SeriesId": series, "UserData": ud},
		{"Id": id("m1", "M-NEW"), "Type": "Movie", "Name": "Film", "ProductionYear": 2020, "RunTimeTicks": 2 * hour,
			"ProviderIds": map[string]any{"Tmdb": "55"}, "UserData": ud},
	}
	for n, ep := range []string{id("7", "E7"), id("8", "E8")} {
		all = append(all, map[string]any{
			"Id": ep, "Type": "Episode", "Name": fmt.Sprintf("Part %d", n+1), "SeriesId": series, "SeasonId": season,
			"SeriesName": "Show", "ParentIndexNumber": 1, "IndexNumber": n + 1, "RunTimeTicks": hour, "UserData": ud,
		})
	}
	if moved {
		// The new server adds a longer version and lists the item with its
		// runtime; only the details give the old version its own.
		all[3]["RunTimeTicks"] = hour * 6 / 5
	}
	return id("old-server", "new-server"), all
}

const hour = int64(36_000_000_000)

func (f *movedEmby) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	server, all := f.library()
	w.Header().Set("Content-Type", "application/json")
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	list := func(keep func(map[string]any) bool) {
		out := slices.DeleteFunc(slices.Clone(all), func(it map[string]any) bool { return !keep(it) })
		reply(map[string]any{"Items": out, "TotalRecordCount": len(out)})
	}
	q := r.URL.Query()
	path := r.URL.Path
	switch {
	case path == "/emby/System/Info/Public":
		reply(map[string]any{"Id": server, "ServerName": "fake"})
	case path == "/emby/Users/u1/Items" && q.Get("Ids") != "":
		ids := strings.Split(q.Get("Ids"), ",")
		list(func(it map[string]any) bool {
			return slices.ContainsFunc(ids, func(id string) bool { return strings.EqualFold(id, it["Id"].(string)) })
		})
	case path == "/emby/Users/u1/Items" && q.Get("AnyProviderIdEquals") != "":
		want := strings.Split(strings.ToLower(q.Get("AnyProviderIdEquals")), ",")
		list(func(it map[string]any) bool {
			ids, _ := it["ProviderIds"].(map[string]any)
			for k, v := range ids {
				if slices.Contains(want, strings.ToLower(k)+"."+v.(string)) && it["Type"] == q.Get("IncludeItemTypes") {
					return true
				}
			}
			return false
		})
	case path == "/emby/Users/u1/Items" && q.Get("SearchTerm") != "":
		list(func(it map[string]any) bool {
			return strings.Contains(it["Name"].(string), q.Get("SearchTerm")) && it["Type"] == q.Get("IncludeItemTypes")
		})
	case strings.HasPrefix(path, "/emby/Users/u1/Items/"):
		id := strings.TrimPrefix(path, "/emby/Users/u1/Items/")
		for _, it := range all {
			if strings.EqualFold(it["Id"].(string), id) {
				if it["Id"] == "E7" {
					it["MediaSources"] = []any{map[string]any{"RunTimeTicks": hour * 6 / 5}, map[string]any{"RunTimeTicks": hour}}
				}
				reply(it)
				return
			}
		}
		http.Error(w, `{"Message":"Item not found"}`, http.StatusNotFound)
	case strings.HasPrefix(path, "/emby/Shows/") && strings.HasSuffix(path, "/Episodes"),
		strings.HasPrefix(path, "/emby/Shows/") && strings.HasSuffix(path, "/Seasons"):
		parts := strings.Split(path, "/")
		series, typ := parts[3], map[string]string{"Episodes": "Episode", "Seasons": "Season"}[parts[4]]
		if !slices.ContainsFunc(all, func(it map[string]any) bool { return strings.EqualFold(it["Id"].(string), series) }) {
			http.NotFound(w, r)
			return
		}
		list(func(it map[string]any) bool {
			return it["Type"] == typ && strings.EqualFold(it["SeriesId"].(string), series)
		})
	case strings.HasPrefix(path, "/emby/Sessions/Playing"):
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

// TestUpkeepRebindsAfterServerChange swaps the server under a profile: the
// entries leave the lists, are found again by identity, and come back under
// the new IDs with their progress.
func TestUpkeepRebindsAfterServerChange(t *testing.T) {
	emby := &movedEmby{}
	upstream := httptest.NewServer(emby)
	defer upstream.Close()
	s, _ := newTestServer(t, upstream.URL, "profile: local")
	px := httptest.NewServer(s)
	defer px.Close()

	call := func(method, path, body string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(method, px.URL+path, strings.NewReader(body))
		req.Header.Set("X-Emby-Token", "tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var v map[string]any
		json.NewDecoder(resp.Body).Decode(&v)
		return v
	}
	settle := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); !done(); {
			if time.Now().After(deadline) {
				t.Fatalf("%s: profile %+v", what, s.Profile())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	resume := func() []string {
		var out []string
		for _, it := range call("GET", "/emby/Users/u1/Items/Resume?MediaTypes=Video&IncludeNextUp=false", "")["Items"].([]any) {
			m := it.(map[string]any)
			out = append(out, fmt.Sprintf("%s@%.0f", m["Id"], m["UserData"].(map[string]any)["PlaybackPositionTicks"]))
		}
		return out
	}

	call("GET", "/emby/System/Info/Public", "")
	call("GET", "/emby/Users/u1/Items/7", "")
	call("GET", "/emby/Users/u1/Items/m1", "")
	call("POST", "/emby/Sessions/Playing/Stopped", fmt.Sprintf(`{"ItemId":"7","PositionTicks":%d}`, hour/2))
	call("POST", "/emby/Sessions/Playing/Stopped", fmt.Sprintf(`{"ItemId":"m1","PositionTicks":%d}`, hour))
	if got := s.profile.Server(); got != "old-server" {
		t.Fatalf("server %q, want the one system info named", got)
	}
	// The first look, before any entry, found nothing to do; skip its wait.
	s.upkeep.mu.Lock()
	s.upkeep.next = time.Time{}
	s.upkeep.mu.Unlock()
	resume()
	settle("first check", func() bool { p := s.Profile(); return !p.Running && p.Run != nil && p.Run.Checked == 4 })
	if got := resume(); !slices.Equal(got, []string{"m1@36000000000", "7@18000000000"}) {
		t.Fatalf("resume %v before the move", got)
	}

	emby.move()
	call("GET", "/emby/System/Info/Public", "") // a new server ID: upkeep is due at once
	resume()
	settle("rebind", func() bool { p := s.Profile(); return !p.Running && p.Run != nil && p.Run.Rebound == 2 })
	if p := s.Profile(); p.Run.Unbound != 2 || p.Entries != 2 || len(p.Unbound) != 0 || p.Run.Error != "" {
		t.Errorf("after the move: %+v, run %+v", p, *p.Run)
	}
	if got := resume(); !slices.Equal(got, []string{"M-NEW@36000000000", "E7@18000000000"}) {
		t.Errorf("resume %v after the move, want the same progress under the new IDs", got)
	}
	if e := s.profile.Get("e7"); e.Series != "s-new" || e.Season != "se-new" {
		t.Errorf("the rebound episode names series %q and season %q", e.Series, e.Season)
	}
	next := call("GET", "/emby/Shows/NextUp?UserId=u1&LegacyNextUp=true", "")
	if items := next["Items"].([]any); len(items) != 1 || items[0].(map[string]any)["Id"] != "E7" {
		t.Errorf("next up %v, want the episode in progress, found through its new series", items)
	}
}

// TestUpkeepLeavesUnknownEntriesUnbound keeps an entry the server lost and
// nothing identifies, and says why.
func TestUpkeepLeavesUnknownEntriesUnbound(t *testing.T) {
	emby := &movedEmby{}
	upstream := httptest.NewServer(emby)
	defer upstream.Close()
	s, _ := newTestServer(t, upstream.URL, "profile: local")
	s.profile.Update("gone", func(e *profile.Entry) { e.Favorite = true })
	px := httptest.NewServer(s)
	defer px.Close()

	req, _ := http.NewRequest("GET", px.URL+"/emby/Users/u1/Items/Resume?MediaTypes=Video", nil)
	req.Header.Set("X-Emby-Token", "tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for deadline := time.Now().Add(10 * time.Second); ; {
		p := s.Profile()
		if !p.Running && p.Run != nil {
			if len(p.Unbound) != 1 || !p.Unbound[0].Favorite || p.Unbound[0].Why != "nothing identifies it" {
				t.Errorf("unbound %+v", p.Unbound)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("upkeep never ran: %+v", p)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
