package profile

import (
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func num(n int) *int { return &n }

func TestMatch(t *testing.T) {
	ep := func(id string, s, e int, runtimes ...int64) Candidate {
		return Candidate{ID: id, Meta: Meta{Type: "Episode", Identity: Identity{SeasonNo: num(s), EpisodeNo: num(e)}}, Runtimes: runtimes}
	}
	movie := func(id, name string, year int, ids Providers, runtimes ...int64) Candidate {
		return Candidate{ID: id, Meta: Meta{Type: "Movie", Identity: Identity{Name: name, Year: year, IDs: ids}}, Runtimes: runtimes}
	}
	wantEp := Meta{Type: "Episode", Runtime: hour, Identity: Identity{SeasonNo: num(2), EpisodeNo: num(5)}}
	for _, c := range []struct {
		name    string
		want    Meta
		cands   []Candidate
		id, why string
	}{
		{"episode by numbers and a version's runtime", wantEp,
			[]Candidate{ep("a", 2, 4, hour), ep("b", 2, 5, 2*hour, hour+10*ticksPerSecond), ep("c", 1, 5, hour)}, "b", ""},
		{"episode whose runtime differs", wantEp, []Candidate{ep("b", 2, 5, 2*hour)}, "", "runtime differs"},
		{"episode missing", wantEp, []Candidate{ep("a", 1, 1)}, "", "no episode S02E05"},
		{"episode by provider ID over numbers",
			Meta{Type: "Episode", Identity: Identity{IDs: Providers{Tmdb: "9"}, SeasonNo: num(1), EpisodeNo: num(1)}},
			[]Candidate{ep("a", 1, 1), {ID: "b", Meta: Meta{Type: "Episode", Identity: Identity{IDs: Providers{Tmdb: "9"}}}}}, "b", ""},
		{"movie by name and year, ignoring case and punctuation",
			Meta{Type: "Movie", Runtime: hour, Identity: Identity{Name: "Spider-Man: No Way Home", Year: 2021}},
			[]Candidate{movie("a", "spider man no way home", 2022, Providers{}, hour), movie("b", "Spider-Man", 2002, Providers{}, hour)}, "a", ""},
		{"a remake of the same name is another year",
			Meta{Type: "Movie", Identity: Identity{Name: "Dune", Year: 2021}},
			[]Candidate{movie("a", "Dune", 1984, Providers{})}, "", "not found"},
		{"conflicting provider IDs rule a candidate out",
			Meta{Type: "Movie", Identity: Identity{Name: "Dune", Year: 2021, IDs: Providers{Tmdb: "438631"}}},
			[]Candidate{movie("a", "Dune", 2021, Providers{Tmdb: "1"}), movie("b", "Dune", 2021, Providers{})}, "b", ""},
		{"two candidates are no match",
			Meta{Type: "Movie", Identity: Identity{Name: "Dune", Year: 2021}},
			[]Candidate{movie("a", "Dune", 2021, Providers{}), movie("b", "Dune", 2021, Providers{})}, "", "2 items match"},
		{"another type is no match",
			Meta{Type: "Series", Identity: Identity{Name: "Dune"}},
			[]Candidate{movie("a", "Dune", 2021, Providers{})}, "", "not found"},
		{"an entry without identity", Meta{Type: "Movie"}, []Candidate{movie("a", "Dune", 2021, Providers{})}, "", "nothing identifies it"},
	} {
		got, why := Match(c.want, c.cands)
		if got.ID != c.id || why != c.why {
			t.Errorf("%s: matched %q (%q), want %q (%q)", c.name, got.ID, why, c.id, c.why)
		}
	}
}

// TestServerChange follows entries through a new server: due at once,
// unbound when gone, and rebound with their series to the new IDs, merged
// with what was played there since.
func TestServerChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.json")
	s, _ := Open(path)
	t0 := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	s.SetServer("old", t0)
	s.Learn("show", Meta{Type: "Series", Folder: true, Identity: Identity{Name: "Show", IDs: Providers{Tvdb: "1"}}})
	s.Learn("ep1", Meta{Type: "Episode", Runtime: hour, Series: "show", Season: "s1",
		Identity: Identity{Name: "Pilot", SeriesName: "Show", SeasonNo: num(1), EpisodeNo: num(1)}})
	s.Learn("film", Meta{Type: "Movie", Runtime: 2 * hour, Identity: Identity{Name: "Film", Year: 2020}})
	s.MarkPlayed("ep1", t0)
	s.Started("film", t0.Add(time.Hour))
	s.Progress("film", hour, t0.Add(time.Hour))
	s.Update("film", func(e *Entry) { e.Favorite = true })
	s.SetConfig("u-old", []byte(`{"HidePlayedInLatest":false}`))
	s.Confirm(s.Due(t0, time.Hour), t0)
	if due := s.Due(t0, time.Hour); len(due) != 0 {
		t.Fatalf("confirmed entries are due: %v", due)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if s, _ = Open(path); s.Get("show").Name != "Show" {
		t.Fatal("the series an entry names did not survive a restart")
	}

	t1 := t0.Add(48 * time.Hour)
	if !s.SetServer("new", t1) {
		t.Fatal("a new server ID was not reported")
	}
	if due := s.Due(t1, 24*time.Hour); !slices.Contains(due, "ep1") || !slices.Contains(due, "film") || !slices.Contains(due, "show") {
		t.Errorf("after a server change, due %v; want every entry and parent", due)
	}
	s.Learn("film2", Meta{Type: "Movie", Runtime: 2 * hour}) // the same film, played on the new server already
	s.Started("film2", t1)
	s.Progress("film2", hour/2, t1)
	if n := s.Unbind([]string{"ep1", "film", "show"}, "gone"); n != 2 {
		t.Errorf("unbound %d entries, want 2", n)
	}
	if got := s.IDs(func(Entry) bool { return true }, 10); !slices.Equal(got, []string{"film2"}) {
		t.Errorf("entries %v after unbinding, want only the new one", got)
	}
	lost := s.Lost(t1, time.Hour)
	if len(lost) != 2 || lost[0].ID != "film" || lost[1].SeriesMeta.Name != "Show" {
		t.Fatalf("lost %+v; want the film first, and the episode with its series", lost)
	}

	s.Rebind([]Rebound{
		{Old: "ep1", New: "e-1", Meta: Meta{Type: "Episode", Series: "s-new", Season: "se-new", Identity: Identity{Name: "Pilot"}}},
		{Old: "film", New: "film2", Meta: Meta{Type: "Movie", Runtime: 2 * hour}},
	}, map[string]string{"show": "s-new", "s1": "se-new"}, nil, t1)
	ep := s.Get("e-1")
	if !ep.Played || ep.Series != "s-new" || ep.SeasonNo == nil || *ep.SeasonNo != 1 {
		t.Errorf("rebound episode %+v; want played, under the new series, its numbers kept", ep)
	}
	if s.Get("s-new").Name != "Show" {
		t.Error("the series' identity did not carry over to its new ID")
	}
	film := s.Get("film2")
	if !film.Favorite || film.PlayCount != 2 || film.Position != hour/2 || film.Name != "Film" {
		t.Errorf("merged film %+v; want the favorite, both plays, the newer position and the old name", film)
	}
	if len(s.Lost(t1, 0)) != 0 {
		t.Error("rebound entries are still unbound")
	}

	s.AdoptConfig("u-new")
	if string(s.Config("u-new")) != `{"HidePlayedInLatest":false}` {
		t.Error("the one configuration set aside was not adopted by the new user")
	}
}

func TestRebindRecordsWhyAndWaits(t *testing.T) {
	s, _ := Open("")
	s.SetServer("a", time.Now())
	s.Update("x", func(e *Entry) { e.Favorite = true })
	s.Unbind([]string{"x"}, "gone")
	now := time.Now()
	s.Rebind(nil, nil, map[string]string{"x": "not found"}, now)
	if len(s.Lost(now.Add(time.Minute), time.Hour)) != 0 {
		t.Error("an entry just searched for is due again within the retry")
	}
	if l := s.Lost(now.Add(2*time.Hour), time.Hour); len(l) != 1 || l[0].Why != "not found" {
		t.Errorf("lost %+v; want the entry with why it was not found", l)
	}
}

func TestVersionOneFileLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.json")
	if err := writeFile(path, `{"items":{"7":{"played":true,"type":"Episode","series":"s"}},"configs":{"u":{}}}`); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Get("7").Played || s.Server() != "" {
		t.Fatal("a version 1 profile did not load as it was")
	}
	if s.SetServer("srv", time.Now()) {
		t.Error("the first server ID seen counts as a change")
	}
	if due := s.Due(time.Now(), time.Hour); !slices.Equal(due, []string{"7", "s"}) {
		t.Errorf("due %v; want the entry and the series it names", due)
	}
}
