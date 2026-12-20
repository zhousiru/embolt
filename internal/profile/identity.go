package profile

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// Identity is what names an item on any server: its titles, numbers and
// provider IDs, and none of the server's own IDs.
type Identity struct {
	Name       string    `json:"name,omitempty"`
	Year       int       `json:"year,omitempty"`
	IDs        Providers `json:"ids,omitzero"`
	SeriesName string    `json:"seriesName,omitempty"`
	SeasonNo   *int      `json:"seasonNo,omitempty"`  // an episode's season, or a season's own number
	EpisodeNo  *int      `json:"episodeNo,omitempty"` // an episode's number in its season
}

// Providers are the metadata providers' IDs for an item. Each provider's
// IDs are unique only within a kind of item: TMDB numbers movies and series
// separately.
type Providers struct {
	Tmdb string `json:"tmdb,omitempty"`
	Imdb string `json:"imdb,omitempty"`
	Tvdb string `json:"tvdb,omitempty"`
}

// Known reports whether the identity says what the item is.
func (id Identity) Known() bool { return id.Name != "" || id.IDs.Any() }

func (id *Identity) merge(o Identity) {
	id.Name = cmp.Or(o.Name, id.Name)
	id.Year = cmp.Or(o.Year, id.Year)
	id.IDs.Tmdb = cmp.Or(o.IDs.Tmdb, id.IDs.Tmdb)
	id.IDs.Imdb = cmp.Or(o.IDs.Imdb, id.IDs.Imdb)
	id.IDs.Tvdb = cmp.Or(o.IDs.Tvdb, id.IDs.Tvdb)
	id.SeriesName = cmp.Or(o.SeriesName, id.SeriesName)
	if o.SeasonNo != nil {
		id.SeasonNo = o.SeasonNo
	}
	if o.EpisodeNo != nil {
		id.EpisodeNo = o.EpisodeNo
	}
}

func (id Identity) equal(o Identity) bool {
	return id.Name == o.Name && id.Year == o.Year && id.IDs == o.IDs && id.SeriesName == o.SeriesName &&
		sameNumber(id.SeasonNo, o.SeasonNo) && sameNumber(id.EpisodeNo, o.EpisodeNo)
}

func sameNumber(a, b *int) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// Any reports whether any provider ID is known.
func (p Providers) Any() bool { return p != Providers{} }

// Query is p as Emby's AnyProviderIdEquals list.
func (p Providers) Query() string {
	var out []string
	for _, kv := range p.pairs() {
		out = append(out, kv[0]+"."+kv[1])
	}
	return strings.Join(out, ",")
}

func (p Providers) pairs() [][2]string {
	var out [][2]string
	for _, kv := range [][2]string{{"Tvdb", p.Tvdb}, {"Tmdb", p.Tmdb}, {"Imdb", p.Imdb}} {
		if kv[1] != "" {
			out = append(out, kv)
		}
	}
	return out
}

// shares reports whether p and o have a provider ID in common.
func (p Providers) shares(o Providers) bool {
	return p.Tmdb != "" && p.Tmdb == o.Tmdb || p.Imdb != "" && p.Imdb == o.Imdb || p.Tvdb != "" && p.Tvdb == o.Tvdb
}

// conflicts reports whether p and o give one provider different IDs: they
// are different items.
func (p Providers) conflicts(o Providers) bool {
	differ := func(a, b string) bool { return a != "" && b != "" && a != b }
	return differ(p.Tmdb, o.Tmdb) || differ(p.Imdb, o.Imdb) || differ(p.Tvdb, o.Tvdb)
}

// Candidate is an item on the server that an unbound entry may be.
type Candidate struct {
	ID string
	Meta
	Runtimes []int64 // of the item and of each of its versions, in ticks
}

// Match picks the candidate that is the item want describes, or says why
// none is. Provider IDs decide first; then an episode's or season's
// numbers, or else the name and year; and a known runtime must agree with
// one of the candidate's versions. More than one candidate left is no
// match: a wrong rebind is worse than none.
func Match(want Meta, cands []Candidate) (Candidate, string) {
	cands = slices.DeleteFunc(slices.Clone(cands), func(c Candidate) bool {
		return c.Type != "" && want.Type != "" && c.Type != want.Type || c.IDs.conflicts(want.IDs)
	})
	if want.IDs.Any() {
		if same := keep(cands, func(c Candidate) bool { return c.IDs.shares(want.IDs) }); len(same) > 0 {
			if len(same) == 1 {
				return same[0], ""
			}
			cands = same
		}
	}
	var missing string
	switch {
	case want.Type == "Episode" && want.SeasonNo != nil && want.EpisodeNo != nil:
		cands = keep(cands, func(c Candidate) bool {
			return sameNumber(c.SeasonNo, want.SeasonNo) && sameNumber(c.EpisodeNo, want.EpisodeNo)
		})
		missing = fmt.Sprintf("no episode S%02dE%02d", *want.SeasonNo, *want.EpisodeNo)
	case want.Type == "Season" && want.SeasonNo != nil:
		cands = keep(cands, func(c Candidate) bool { return sameNumber(c.SeasonNo, want.SeasonNo) })
		missing = fmt.Sprintf("no season %d", *want.SeasonNo)
	case want.Name != "":
		cands = keep(cands, func(c Candidate) bool { return sameName(c.Name, want.Name) && closeYear(c.Year, want.Year) })
		missing = "not found"
	default:
		return Candidate{}, "nothing identifies it"
	}
	if len(cands) == 0 {
		return Candidate{}, missing
	}
	if want.Runtime > 0 {
		if close := keep(cands, func(c Candidate) bool { return closeRuntime(want.Runtime, c.Runtimes) }); len(close) > 0 {
			cands = close
		} else {
			return Candidate{}, "runtime differs"
		}
	}
	if len(cands) > 1 {
		return Candidate{}, fmt.Sprintf("%d items match", len(cands))
	}
	return cands[0], ""
}

func keep(cands []Candidate, f func(Candidate) bool) []Candidate {
	return slices.DeleteFunc(slices.Clone(cands), func(c Candidate) bool { return !f(c) })
}

// sameName compares titles ignoring case, spaces and punctuation.
func sameName(a, b string) bool {
	fold := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
				return -1
			}
			return unicode.ToLower(r)
		}, s)
	}
	return a != "" && fold(a) == fold(b)
}

// closeYear allows a year either way: servers date a release differently.
func closeYear(a, b int) bool { return a == 0 || b == 0 || a-b <= 1 && b-a <= 1 }

// closeRuntime reports whether one of a candidate's runtimes is within 2%,
// or 30 s, of want. A candidate of unknown runtime does not disagree.
func closeRuntime(want int64, runtimes []int64) bool {
	known := slices.DeleteFunc(slices.Clone(runtimes), func(r int64) bool { return r <= 0 })
	slack := max(want/50, 30*ticksPerSecond)
	return len(known) == 0 || slices.ContainsFunc(known, func(r int64) bool { return r-want <= slack && want-r <= slack })
}
