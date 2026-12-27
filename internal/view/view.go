// Package view holds the pane's DTOs and is the source of web/src/api/types.gen.ts.
// Secrets stay out by construction: no type here has a field for a
// subscription URL, credential, server address or token.
package view

import "time"

type Status struct {
	Version     string    `json:"version"`
	Started     time.Time `json:"started"`
	Upstream    string    `json:"upstream"` // host only
	Primary     *NodeRef  `json:"primary,omitempty"`
	Nodes       int       `json:"nodes"`
	Usable      int       `json:"usable"`   // breaker closed
	Measured    int       `json:"measured"` // usable, with a rate measured
	Testing     *NodeRef  `json:"testing,omitempty"`
	TestsPaused time.Time `json:"testsPaused,omitzero"` // until, after the server refused a test
	Sessions    []Session `json:"sessions"`             // playing, oldest first
	Recent      []Session `json:"recent"`               // ended within a day, newest first
	Limits      Limits    `json:"limits"`
	Store       Store     `json:"store"`
	Links       string    `json:"links"`                // redirect links: none seen, shared or bound
	Reloaded    time.Time `json:"reloaded,omitzero"`    // the config last loaded
	ReloadError time.Time `json:"reloadError,omitzero"` // the last reload that failed, if after Reloaded
}

// Store is the media store: bytes held in memory and on disk, and how
// ranged media requests were answered since start.
type Store struct {
	MemoryBytes int64 `json:"memoryBytes"`
	MemoryLimit int64 `json:"memoryLimit"`
	DiskBytes   int64 `json:"diskBytes"`
	DiskLimit   int64 `json:"diskLimit"` // 0 without a disk cache
	Held        int64 `json:"held"`      // requests answered from held bytes
	Upstream    int64 `json:"upstream"`  // requests that asked upstream first
}

// Limits are the control settings the pane draws against.
type Limits struct {
	LowMarkSeconds   float64 `json:"lowMarkSeconds"`
	ReadAheadSeconds float64 `json:"readAheadSeconds"`
	ExitIPs          int     `json:"exitIPs"` // most a session reads through in 15 min, 0 for no limit
}

type NodeRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Session is one playback as of its controller's last step, or as it ended.
type Session struct {
	Key          string    `json:"key"`
	State        string    `json:"state"` // starting, ok, risk, low, idle or ended
	Media        NodeRef   `json:"media"`
	Players      int       `json:"players"` // open player connections
	BitrateMbps  float64   `json:"bitrateMbps"`
	AheadSeconds float64   `json:"aheadSeconds"` // media in Embolt's read-ahead
	FetchedMbps  float64   `json:"fetchedMbps"`  // read from upstream over the last step
	NodeMbps     float64   `json:"nodeMbps"`     // the media node's average rate, 0 if not measured
	Connections  int       `json:"connections"`  // upstream connections of its main read
	Failovers    int       `json:"failovers"`
	Tests        int       `json:"tests"`
	ExitIPs      int       `json:"exitIPs"`    // it read through within the last 15 min
	LowSeconds   float64   `json:"lowSeconds"` // behind with the read-ahead under the low mark
	Started      time.Time `json:"started"`
	Ended        time.Time `json:"ended,omitzero"`
	Item         *Item     `json:"item,omitempty"` // unknown until a player fetches the item's details
}

// Item is what a session plays, as the player's own request for the item's
// details showed it.
type Item struct {
	ID         string `json:"id"`
	Type       string `json:"type"` // Movie, Episode, Audio, ...
	Name       string `json:"name"`
	SeriesName string `json:"seriesName,omitempty"`
	Season     *int   `json:"season,omitempty"`
	Episode    *int   `json:"episode,omitempty"`
	Year       int    `json:"year,omitempty"`
	Image      bool   `json:"image"` // served at /api/v1/items/{id}/image
}

// SessionDetail is a session with its recent steps. Once the session has
// been forgotten, only its events remain.
type SessionDetail struct {
	Session *Session `json:"session,omitempty"`
	History []Point  `json:"history"` // oldest first, up to 10 min
	Events  []Event  `json:"events"`
	Files   []File   `json:"files"` // files it reads, while it plays
}

// File is one media file a session reads: what the store holds of it, and
// where players read it.
type File struct {
	Size          int64     `json:"size"` // bytes, -1 until upstream answers
	Spans         []Span    `json:"spans"`
	Regions       []Region  `json:"regions"`
	Test          *Range    `json:"test,omitempty"` // the stretch a speed test reads
	Connections   int       `json:"connections"`
	NoStripeUntil time.Time `json:"noStripeUntil,omitzero"` // striping did not help on its node
}

// Span is a run of held bytes, in memory or only on disk.
type Span struct {
	From int64 `json:"from"`
	To   int64 `json:"to"` // exclusive
	Disk bool  `json:"disk"`
}

type Range struct {
	From int64 `json:"from"`
	To   int64 `json:"to"` // exclusive
}

// Region is where a player reads: the furthest byte handed to it and how far
// the bytes held run past it.
type Region struct {
	At      int64 `json:"at"`
	Ahead   int64 `json:"ahead"` // the end of the held run from At
	Playing bool  `json:"playing"`
}

// Point is one step of a session.
type Point struct {
	At    time.Time `json:"at"`
	Ahead float64   `json:"ahead"` // s of read-ahead
	Mbps  float64   `json:"mbps"`  // fetched
	Conns int       `json:"conns"` // upstream connections of the main read
}

// Estimate is a moving average of a node's measurements.
type Estimate struct {
	Measured bool    `json:"measured"`
	Mean     float64 `json:"mean"`
}

type Node struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Protocol    string    `json:"protocol"`
	Provider    string    `json:"provider"`
	RTTMs       Estimate  `json:"rttMs"`
	RateMbps    Estimate  `json:"rateMbps"`
	Sampled     time.Time `json:"sampled,omitzero"`  // its last rate sample
	Health      string    `json:"health"`            // up, untried or down: how its latest attempt ended
	Failure     string    `json:"failure,omitempty"` // while down: denied, timeout, refused, reset, eof, tls or error
	BreakerOpen bool      `json:"breakerOpen"`
	OpenUntil   time.Time `json:"openUntil,omitzero"`
	BackoffSecs float64   `json:"backoffSeconds"` // the breaker's last cooldown, 30 s doubling to 10 min
	Roles       []string  `json:"roles"`          // primary, media, pinned
}

// Filtered is a node a provider's filter or exclude-filter left out.
type Filtered struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
}

// Settings are the settings in effect, without any secret: no URL, path or
// credential.
type Settings struct {
	ReadAheadSeconds   float64    `json:"readAheadSeconds"`
	Connections        int        `json:"connections"`
	ExitIPs            int        `json:"exitIPs"` // most a session reads through in 15 min, 0 for no limit
	CacheMB            int64      `json:"cacheMB"`
	ImageCacheMB       int64      `json:"imageCacheMB"`
	Redirect           string     `json:"redirect"` // follow or pass
	Profile            string     `json:"profile"`  // upstream or local
	ResumeSeriesPoster bool       `json:"resumeSeriesPoster"`
	PinPrimary         string     `json:"pinPrimary"`
	PinMedia           string     `json:"pinMedia"`
	Providers          []Provider `json:"providers"`
	Inline             int        `json:"inline"` // inline proxies
	Filtered           []Filtered `json:"filtered"`
}

type Provider struct {
	Name          string `json:"name"`
	Filter        string `json:"filter"`
	ExcludeFilter string `json:"excludeFilter"`
	Nodes         int    `json:"nodes"`
	Filtered      int    `json:"filtered"`
}

type NodeDetail struct {
	Node    `tstype:",extends"`
	Samples []Sample `json:"samples"`
}

type Sample struct {
	Time   time.Time `json:"time"`
	Kind   string    `json:"kind"`
	Mbps   float64   `json:"mbps"`
	TTFBMs float64   `json:"ttfbMs"`
	Status int       `json:"status,omitempty"` // final HTTP status, when known
	Error  string    `json:"error"`
}

type Event struct {
	Time    time.Time         `json:"time"`
	Level   string            `json:"level"`
	Message string            `json:"message"`
	Attrs   map[string]string `json:"attrs"`
}

// Profile is the local profile: the entries it keeps, and those whose items
// the server's IDs no longer reach.
type Profile struct {
	Local         bool          `json:"local"` // profile: local
	Entries       int           `json:"entries"`
	Named         int           `json:"named"`   // entries Embolt can find again by identity
	Unbound       []UnboundItem `json:"unbound"` // most recently played first
	ServerChanged time.Time     `json:"serverChanged,omitzero"`
	LostConfigs   int           `json:"lostConfigs"` // user settings set aside when the server changed
	Running       bool          `json:"running"`     // an upkeep run is under way
	Run           *ProfileRun   `json:"run,omitempty"`
}

// UnboundItem is an entry whose item the server no longer has under its ID,
// kept until Embolt finds the item again.
type UnboundItem struct {
	Type       string    `json:"type"`
	Name       string    `json:"name"`
	SeriesName string    `json:"seriesName,omitempty"`
	Season     *int      `json:"season,omitempty"`
	Episode    *int      `json:"episode,omitempty"`
	Year       int       `json:"year,omitempty"`
	LastPlayed time.Time `json:"lastPlayed,omitzero"`
	Played     bool      `json:"played"`
	Resume     bool      `json:"resume"`
	Favorite   bool      `json:"favorite"`
	Why        string    `json:"why"`            // why the last search did not find it
	Tried      time.Time `json:"tried,omitzero"` // zero until searched for
}

// ProfileRun is the last upkeep run that had work: entries checked against
// the server, unbound, and found again.
type ProfileRun struct {
	Started    time.Time `json:"started"`
	Finished   time.Time `json:"finished"`
	Checked    int       `json:"checked"`
	Unbound    int       `json:"unbound"`
	Rebound    int       `json:"rebound"`
	Unresolved int       `json:"unresolved"`
	Error      string    `json:"error,omitempty"`
}
