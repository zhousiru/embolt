# Embolt

Embolt sits between your Emby apps and one Emby server and sends each request
through the [mihomo](https://github.com/metacubex/mihomo) node best suited to it:

- **Control traffic** (browsing, API, images, websocket) rides one sticky
  *primary* node, the quickest to deliver a page of browsing: low latency and
  enough speed for its images. Images and subtitles come from a local disk cache.
- **Video** rides a *media* node fast enough for the bitrate, through a 120 s
  read-ahead buffer, over two connections when one falls short. What it
  fetched stays in memory and on disk, so a seek back, or a seek forward
  into a stretch already read, plays at once. When the media node stalls
  or fails, the stream resumes at the next byte, on a new connection or on
  another node, and the player never sees the switch.

Nodes rank themselves from real traffic to your Emby server. One controller
leaves each session on its node while that keeps up, moves it only when the
node fails or falls behind the bitrate, and has one other node tested and
ready for then. In any 15 minutes a playback reads through at most four exit
IPs (`media.exit_ips`), and more only when none of them works.

Embolt is not affiliated with Emby LLC, and it is not a tool for evading a
server's rules on IPs, streams or downloads.

## Run it

```sh
mkdir -p config data
cp config.example.yaml config/config.yaml   # set upstream.url and your provider
docker compose up -d                        # edit compose.yaml's OWNER first
```

Point your Emby apps at `http://<host>:8096` instead of the server. The pane
is on `http://<host>:9090`: what is playing, each session's file (what the
cache holds, where the player is, the connections it uses) and its last 10
minutes of buffer and rate with its switches, denials and speed tests; every
node in the order Embolt picks it, with its health and any pause; the
browsing node's failovers and the media cache; activity in plain sentences;
with a local profile, the watch history entries the server no longer has;
and the settings in effect, with the nodes your filters leave out. It is
read-only and never shows a secret; to change anything, edit the config,
which reloads by itself.

| Path | Purpose |
| --- | --- |
| `/config/config.yaml` | config, mounted read-only |
| `/data` | node estimates, image cache, last good subscriptions, local profile |
| `:8096` (`:8920` with TLS) | Emby-compatible ingress |
| `:9090` | pane, `/api/v1/*`, `/metrics`, `/healthz` |

## Local profile

With `profile: local`, watch progress, played marks, favorites, likes and
preferences stay in `data_dir/profile.json`, so people sharing one server
account each keep their own. Marks are never sent; playback reports are,
unchanged.

Entries are keyed by the server's item IDs, which only that server
understands. So each entry also keeps the item's identity, learned from what
the server sends: its name and year, its TMDB, IMDb and TVDB IDs, and for an
episode its series, season and episode numbers and runtime. The series and
season an entry names are kept with it.

The profile also records the server's ID, read from its system info. With a
player's credentials, borrowed from one of its requests for as long as the
run lasts and never kept, Embolt checks in the background, a request every
200 ms:

1. every entry's ID once a day, and every entry at once when the server's ID
   changes. An entry the server answers 404 for on its own becomes *unbound*:
   it leaves Continue Watching, Next Up and the other lists, and keeps its
   user data and identity;
2. each unbound entry, by identity: by provider IDs first; then an episode by
   its series' episodes, matching season and episode numbers; a season by
   number; anything else by name and year. A known runtime must agree with
   one of the item's versions, within 2% or 30 s. Exactly one candidate
   rebinds the entry to its new ID, merged with any entry made there since;
   none, or several, leaves it unbound with the reason, searched for again
   every 6 hours.

A user configuration saved before a server change goes to the next user a
player signs in as, when it was the only one. Display preferences stay as they
are. The pane's History page lists the unbound entries and the last check.
Entries kept before this, without an identity, gain one at their first check;
one the server no longer has by then stays unbound: nothing identifies it.

## Continue Watching posters

With a local profile, opt in to using the series poster for episodes without
a primary image in Continue Watching:

```yaml
profile: local
personalization:
  resume_series_poster: true
```

This defaults to `false` and reloads with the config. It adds a fallback only
to the Resume home list, leaving existing episode images, playback queues,
item IDs and local watch state unchanged. Episodes without a series poster
remain unchanged. Image requests keep the player's authentication and size
parameters and use the normal image cache. Refresh Continue Watching after
changing the option; previously loaded lists may remain in the client's cache.

## Excluding nodes

Set `proxy-providers.<provider>.exclude-filter` to a Go regular expression
matching node names that must not be used. For an upstream that prohibits
Japanese exits, combine the provider's existing exclusions with:

```yaml
exclude-filter: '(?i)(?:流量|到期|官网|客服|公告|重置|日本|🇯🇵|japan|\bjp\b|\bjp[0-9]+\b)'
```

Matching subscription nodes are removed before entering the node pool, so
browsing, playback, failover and probes cannot select them. Apply the filter
to every provider; inline `proxies` are not filtered. Names are labels, not
IP geolocation: keep the pattern aligned with your provider's naming.

## How it decides

Every node keeps a moving average of its rate, from 2 s samples of real
playback, and of its RTT, from pings. Each new sample weighs 0.3, so a sag
of a few samples shows at once. A node never measured ranks below every
node measured.

A session starts on the primary when the primary's rate is 1.2× the
bitrate, so browsing and playback share one exit IP; else on the fastest
node. Embolt judges only its own read-ahead and never guesses what the
player holds: a read-ahead that runs out is not a stall, but a node
delivering under the bitrate drains the player.

**A session that holds stays on its node**, however fast another is: a move
gains it nothing, and costs an exit IP. A node is *behind* once it
delivered 3 s of media less than the bitrate calls for, net of what it
delivered over. One step's rate swings widely; the shortfall counts only as
it adds up over consecutive 2 s steps. A step while a connection opens or
ramps up counts for nothing, since a start, a seek, a resume or a switch
costs any node its setup. A full read-ahead or one of 60 s, a switch, or a
spell with no player clears it. How much is left decides what follows:

| Read-ahead | The node is behind | Its connection fails |
| --- | --- | --- |
| 20 s or more | stay | reconnect through it once, then the best other node |
| under 20 s | move to the best other node that carried 1.2× the bitrate within 15 min, or else is faster than its own; with none, the server, not the node, is slow | reconnect through it and through the best other at once, and keep whichever delivers first |

A connection fails when it breaks, brings no answer within 8 s, or no byte
for 4 s. A dead connection says little of its node, hence the reconnect; one
that carried nothing says enough, and gets none. After
a switch a session stays for 20 s. Opening or resuming a stream tries at most
three distinct nodes. A successful resume preserves the byte offset and
validates the file before appending data.

**It keeps a standby**: one other node measured at 1.2× the bitrate within
15 min, so that a move or a failover lands on a node that works. While a
session knows none, it tests the nodes it may move to, best first and one at
a time, until one is; each at most once in 15 min.

**One window.** Some servers count the IPs one stream link is read through,
and revoke a link read through too many in a short time. So in any 15 min a
playback reads through at most `media.exit_ips` of them (default 4; 0 sets no
limit), whatever for: playing, a test, a failover. An IP counts from its first
request until 15 min after its last; then its place is free again. With every
place taken, the nodes behind those IPs are all there is to test and move to,
as long as one of them works; with none left that does, the limit would only
have the player wait, and the playback may use one more. The same 15 min hold
for all that is remembered of a node. Of nodes in equal health, one measured
at 1.2× the bitrate comes first, and one that the session left, that carried
nothing or that measured too slow comes last; one that failed the session
three times gets no reconnect; a test is not repeated; and playing the same
item again on the same device goes on with the same IPs.

Two nodes often share an exit IP, so Embolt asks
`https://1.1.1.1/cdn-cgi/trace` through each working node for its IP, at start
and every 6 h; a node not looked up yet counts as an IP of its own. Without a
limit it never asks. Browsing rides the primary and is not counted.

A final HTTP 403, judged after an expired cached link is resolved again,
may refuse the node's exit IP or the request itself: an expired stream
ticket, a revoked session, an endpoint the user may not call. Only another
node tells them apart, so every lane follows one rule: **a 403 counts
against a node only once another node is allowed the same request.** A
media open, resume or passthrough, a browsing request and an HLS segment
refused on one node are sent once more on another. Allowed there, each
refusing node is denied: its breaker opens at once (30 s, doubling up to
10 min), and a refused primary gives way. Refused there too, the server
refuses the request: no node is blamed, a stream's ticket is renewed as
below, and failing that the player gets the 403, a resumed
stream's held bytes stop answering its players so their next request gets
the 403 too, and for 2 minutes the same request tries one node only. A
stream request refused on a node that was allowed it before asks no other
node: the server revoked its ticket, which is renewed at once. A
ping refused counts only when another node's ping in the round was
answered; an explored stretch refused pauses exploration for 15 min and
blames no node. Successes during a cooldown cannot reset it; after expiry
a success resets the backoff and a fault reopens it. Other HTTP errors
neither fail over nor mark a node healthy: 401, 404, 410, 416 and 429
reach the player; 5xx responses retry once on the same node after two
seconds. HLS segments also fail over once on a transport error.

Some servers sign each stream URL with a ticket (`StreamTicket`) and may
revoke it while the file plays. Embolt keeps the PlaybackInfo request that
earned each ticket, with the player's credentials, in memory only, for at
most 64 media sources and a day after their last use. A ticket refused is
renewed by sending that request again, through the session's media node; the
stream goes on there at the next byte while the player reads the buffer, and
the old URL works for the player from then on. A ticket the server refuses to
renew is tried again after 30 s, doubling up to 5 min, while the file is still
read. `stream ticket renewed`
and `stream ticket not renewed` log each renewal, and `media request
forbidden` what the server answered. After a restart of Embolt a stream
already playing cannot be renewed: the player must start it again.

The primary is the node quickest to deliver
a page of browsing, four round trips and 3 MB, and gives way only to a node
100 ms quicker, while nothing plays. A control request that fails in transport
(connect, TLS handshake, dropped connection) moves the primary to the next
quickest node at once and is sent again there, up to three distinct nodes;
request bodies up to 1 MB are kept for the replay, websocket upgrades are not
replayed. Only when every attempt fails does the player see 502.

Every choice of node, control and media alike, weighs current health before
speed: nodes whose latest request or probe succeeded come first, then nodes
not yet tried since start, then nodes whose latest attempt failed, stalled or
was denied. What the last 15 min say of a node, for media, and speed (burst
time for the primary, rate for media) only order nodes within a tier, so stale estimates never send a play start, failover or
move to a node that just failed while another is known to answer. A healthier
node takes the primary at the next ping round even during playback, and a
failed-over control request asks for an early ping round (at most one a
minute) so health stays current. Exploration still tests nodes in any tier.

Rates are learned from playback alone. Every stream samples its media node,
and a session without a standby tests others beside it: while its media
node keeps reading, another node reads the stretch just past the read-ahead,
up to 32 MB for up to 8 s. Its bytes join the read-ahead when the file's
version and size match, and the media node's connections leave that stretch
to it. A node that fails the test costs the session nothing. One test runs at
a time. A node nobody played through or tested keeps its last rate, however
old.

## Read-ahead, seeks and striping

Embolt assumes only what any Emby server guarantees: byte ranges on a
static stream, an ETag or Last-Modified and a size that change when the
file does, and a token on every request.

**One store per file.** Every byte fetched lands in a per-file store of
1 MiB blocks, keyed by host, path and MediaSourceId, and shared by every
session and player that reads that file. A seek opens a new *region* and
keeps the old one: a seek back reads what is held without asking upstream,
and a region a player returns to resumes where its bytes run out. Up to
four regions per file read at once, the one being played first; a fresh
seek opens its own connection at once, even into a stretch another region
was to fetch later, and takes priority until it holds 8 MiB. A region nobody reads for 30 s
closes; its bytes stay.

**Memory, then disk.** Memory holds up to 512 MiB of all files together.
With `media.cache_mb` above 0, every full block is also written to
`data_dir/media`, in 64 MiB segment files, and survives restarts. Past its
size, it drops files nobody reads, least recently used first, then the
segments of files being read that lie farthest behind, then ahead of,
every player. Memory frees, in order:
files nobody reads, least recently used; then bytes outside every
player's read-ahead; then read-ahead already on disk, farthest first. It
never frees the next bytes to be played, or read-ahead with no copy on
disk. The read-ahead window is `control.read_ahead` at the bitrate, capped
at 256 MiB in memory alone, or at a quarter of `media.cache_mb` (between
256 MiB and 1 GiB) with the disk cache.

**Held bytes are checked.** A held byte is served only to a request whose
token upstream accepted for that file in the last 12 h: the token, in the
query, `X-Emby-Token` or `Authorization`, is kept as a hash. Any other
request asks upstream first, with a 1-byte range if the bytes are held.
Every answer's ETag, Last-Modified and size are compared with what is
held; a change drops the file's bytes.

**Striping.** A file's main read starts on one connection. When the
read-ahead is under half its window and upstream delivers under 1.5x the
bitrate, it adds a connection, up to `media.connections` (default 2):
each fetches its own *stripe*, about 6 s of what one connection delivers
(8 to 64 MiB, and at most half the window per connection). Every stripe
rides the session's media node, so a playback still reads through one exit
IP. Once the read-ahead fills three steps running, it drops a connection.
Many nodes cap each TCP flow, and two flows nearly double the rate; others
(QUIC tunnels such as hysteria2, or a per-user rate limit) share one cap,
and striping only adds setup. So when 3 steps of striping deliver less
than 1.2x what one connection did, the file goes back to one connection
on that node for 10 min. A connection kept warm with a 1-byte request
every minute spares the next stripe its connection setup.

**Following a move.** A connection that fails after another connection moved
the session to a new node follows it there.

**Redirect links.** When Emby answers a stream with a redirect (a CDN or
direct link), the node that resolved the link caches it for 10 min. A link
is never used through another node: a signed link seen from a second exit
IP is often revoked or left to hang rather than refused, which stalls every
node. A link that is refused, stalls or fails is dropped, and the next
attempt resolves a fresh one.

### Metrics

Among its series, `/metrics` exports for the media store:

| Metric | Says |
| --- | --- |
| `embolt_media_requests_total{answer}` | media requests answered from the store (`held`) or sent upstream (`upstream`) |
| `embolt_media_first_byte_seconds` | time from a player's request to its first byte |
| `embolt_media_connections` | upstream media connections open |
| `embolt_media_cache_bytes` | bytes in the disk cache |

### Logs

Every choice is logged at info, as `key=value` text, so `docker compose logs`
shows the strategy at work:

| Message | When | Says |
| --- | --- | --- |
| `media request forbidden` | a static media request returns a final 403 | session, node, status and start/resume/passthrough phase |
| `media request not served` | a static media request gets another error, such as 401, 404 or 429, passed on to the player | session, node, status, start/passthrough phase, the host that answered, its `Retry-After` and reason |
| `playback started` | a session starts | its node, why, and the fastest nodes as `node Mbps` |
| `session` | every 30 s while it stays | read-ahead, deficit, whether it filled, what upstream delivered, its node's rate, connections, exit IPs in the last 15 min, verdict |
| `move` | a step decides to switch | why, read-ahead, deficit, what upstream delivered, the fastest others |
| `switched` | a feed reconnects on another node | `reason` risk, stall or error, read-ahead, both nodes' rates, exit IPs in the last 15 min |
| `reconnected` | a feed resumes on the same node after a stall or error | node, `reason`, read-ahead |
| `media attempt failed` | an upstream media attempt fails | node, `phase` answer (no answer in 8 s) or transfer (no byte for 4 s, or an error), `link` direct, cached or resolved, MB read, age, and time since a pause |
| `raced` | a failover opens two nodes at once | both nodes and the one that answered first |
| `link dropped` | a node's cached redirect link is refused, stalls or fails | node, the link's host, why |
| `stream ended early` | no node could continue a stream | node, error |
| `media cache: memory full` / `disk behind` | memory cannot be freed, or disk writes lag (at most once a minute) | memory, disk, what was freed |
| `striping` | a file adds or drops a connection | connections, read-ahead, what upstream delivered, or why it dropped one |
| `explore` / `explored` | a speed test starts / ends | the node, why it was tested, what it delivered, its rate after, its `link` |
| `primary switched` | the primary changes | burst times of both |
| `control request failed over` | a control request is sent again on another node | path, both nodes, the error |
| `exits found` | nodes' exit IPs were looked up | nodes known, their distinct IPs, nodes unknown |
| `pinged` | each ping round | nodes, how many answered |
| `breaker open` | a node faults 3 times, or returns a final 403 another node is allowed past | until when |
| `request refused by the server` | a request is refused on two nodes, or again on one within 2 min | session, phase (start, resume, passthrough, control, hls), the nodes |
| `playback ended` | a session ends | node, failovers, tests, minutes |
| `profile server changed` | the server's ID differs from the profile's | every entry is checked at once |
| `profile entry rebound` | an unbound entry is found again | the item, its old and new ID |
| `profile upkeep` | a check of the local profile had work | entries confirmed, unbound, found again, not found |

```sh
docker compose logs embolt | grep -E 'msg="?(move|switched|explore)'
```

## Develop

Needs Go 1.26+ and Bun. [Task](https://taskfile.dev) wraps the commands.

```sh
task test        # go vet + go test, no Bun needed (-tags noui)
task dev         # backend on :8096 and :9090, using ./config.yaml
cd web && bun run dev   # pane with hot reload on :3000, API proxied to :9090
task gen         # regenerate web/src/api/types.gen.ts after changing internal/view
task build       # bin/embolt with the pane embedded
```

`eval/run.py old=main new=.` tells whether a change makes playback stall
more: it plays the same simulated films, over the same simulated networks,
through both versions, on a clock that runs an hour in seconds, and compares
the time each film stood still and the exit IPs it was read through. Its networks follow two servers' logs of one
week, so it ranks versions; it does not predict what a viewer sees.

`embolt bench -item <id>` measures one file's delivery through the
configured nodes at 1, 2 and 4 connections, with the config `serve` uses;
it signs in with `EMBOLT_BENCH_USER` and `EMBOLT_BENCH_PASSWORD` (or
`EMBOLT_BENCH_TOKEN`) and signs out at the end. `embolt bench -h` lists its
flags.

| Package | Holds |
| --- | --- |
| `cmd/embolt` | `serve`, `healthcheck`, `bench`, `version` |
| `internal/config` | schema, defaults, validation, hot reload |
| `internal/nodes` | subscriptions, the mihomo wrapper (only importer of mihomo), transports |
| `internal/measure` | node estimates, breaker, ping |
| `internal/control` | roles, switch and migration rules, speed tests, decision logs |
| `internal/proxy` | ingress, classifier, PlaybackInfo, media lane and store, striping, failover, HLS |
| `internal/cache` | image and subtitle disk LRU |
| `internal/view` | secret-free DTOs, source of the TypeScript types |
| `internal/webapi` | pane, API, metrics, event journal |

## License

GPL-3.0, because mihomo is. See `LICENSE` and `THIRD_PARTY_NOTICES`.
