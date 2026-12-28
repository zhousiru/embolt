/**
 * The pane's words, in one place, written to Shopify Polaris's content
 * guidelines (polaris.shopify.com/content):
 *
 * - Sentence case for every heading, label, badge and button.
 * - Plain words over internals: "buffer", not "read-ahead"; "paused", not
 *   "breaker open"; "browsing node", not "primary".
 * - Lead with what matters, then the detail. Numerals, never spelled-out
 *   numbers. No "please", no exclamation marks, no "Error:" prefixes.
 * - Badges are one or two words: a status, never a sentence.
 * - Empty states say what will show here and when.
 * - One term per idea, everywhere. The glossary below is that list.
 */
import type { Event } from '#/api/types.gen'

export type Tone = 'neutral' | 'accent' | 'good' | 'warn' | 'bad'

/** Terms, each with the help text a hover shows. */
export const terms = {
  buffer: { label: 'Buffer', help: 'Video Embolt has already downloaded, ahead of where the player is' },
  lowBuffer: { label: 'Low buffer', help: 'Below this, the player relies on its own buffer' },
  download: { label: 'Download rate', help: 'How fast Embolt is downloading this video from your server' },
  bitrate: { label: 'Bitrate', help: 'The rate the video needs to play without stopping' },
  connections: { label: 'Connections', help: 'Embolt opens a second connection when one can’t keep up with the bitrate' },
  exitIPs: { label: 'Exit IPs', help: 'Addresses your server saw one video read from in 15 min. Some servers cut off a video read from too many, so Embolt goes over the limit only when none of them works.' },
  failovers: { label: 'Failovers', help: 'Times the stream moved to another node because its node failed or stalled' },
  atRisk: { label: 'Time at risk', help: 'Time spent falling behind with a low buffer' },
  browsingNode: { label: 'Browsing node', help: 'Carries browsing, images and API calls. Embolt picks the node that loads pages fastest.' },
  streamingNode: { label: 'Streaming node', help: 'Carries the video for this session' },
  cache: { label: 'Media cache', help: 'Video already downloaded, kept for seeks and replays' },
  cacheHits: { label: 'Served from cache', help: 'Video requests answered without asking your server' },
  speedTest: { label: 'Speed test', help: 'A short download through another node, to learn its speed' },
}

/** A session's state, as a badge. */
export const sessionStates: Record<string, { label: string; tone: Tone; help: string }> = {
  starting: { label: 'Starting', tone: 'accent', help: 'Opening the stream' },
  ok: { label: 'Smooth', tone: 'good', help: 'The node keeps up with the bitrate, or the buffer is long' },
  risk: { label: 'Behind', tone: 'warn', help: 'The node has fallen at least 3 s short of the bitrate, and the buffer is under 60 s' },
  low: { label: 'At risk', tone: 'bad', help: 'Behind with a low buffer. The player may stop to buffer.' },
  idle: { label: 'Idle', tone: 'neutral', help: 'No stream open' },
  ended: { label: 'Ended', tone: 'neutral', help: '' },
}

/** A node's health, as a badge. Ranking puts working nodes first. */
export const healthStates: Record<string, { label: string; tone: Tone; help: string }> = {
  up: { label: 'Working', tone: 'good', help: 'Its last request succeeded' },
  untried: { label: 'Not tried', tone: 'neutral', help: 'Not used since Embolt started' },
  down: { label: 'Failing', tone: 'warn', help: 'Its last request failed. Embolt tries working nodes first.' },
}

/** Why a node's last request failed. */
export const failures: Record<string, string> = {
  denied: 'Your server denied access (403)',
  stall: 'Stalled: no data for 4 s',
  timeout: 'Timed out',
  refused: 'Connection refused',
  reset: 'Connection reset',
  eof: 'Connection closed early',
  tls: 'Secure connection failed',
  error: 'Request failed',
}

export const roles: Record<string, { label: string; help: string }> = {
  primary: { label: 'Browsing', help: terms.browsingNode.help },
  media: { label: 'Streaming', help: 'Carries video for a session now playing' },
  pinned: { label: 'Pinned', help: 'Set in the config. Embolt always uses this node for its role.' },
}

export const linkModes: Record<string, { label: string; help: string }> = {
  none: { label: 'No redirects seen', help: 'Your server streams directly' },
  node: { label: 'Resolved per node', help: 'Your server redirects video to a direct link. Each node requests its own and keeps it for 10 min.' },
}

/** A span of seconds, rounded to what matters: 42 s, 38 min, 1 h 52 min. */
export function duration(seconds: number) {
  const s = Math.round(seconds)
  if (s < 60) return `${s} s`
  const m = Math.round(s / 60)
  if (m < 60) return `${m} min`
  return m % 60 ? `${Math.floor(m / 60)} h ${m % 60} min` : `${m / 60} h`
}

/** Bytes in the largest unit that keeps a whole number in front: 312 MB, 1.4 GB. */
export function bytes(n: number) {
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let i = 0
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024
    i++
  }
  return `${n >= 10 || i === 0 ? n.toFixed(0) : n.toFixed(1)} ${units[i]}`
}

export const percent = (part: number, whole: number) => (whole > 0 ? `${Math.round((part / whole) * 100)}%` : '—')

// Events ----------------------------------------------------------------

export type Category = 'playback' | 'nodes' | 'browsing' | 'system'

export const categories: { id: Category | 'all'; label: string }[] = [
  { id: 'all', label: 'All' },
  { id: 'playback', label: 'Playback' },
  { id: 'nodes', label: 'Nodes' },
  { id: 'browsing', label: 'Browsing' },
  { id: 'system', label: 'System' },
]

const switchReasons: Record<string, string> = {
  risk: 'it fell behind',
  stall: 'it stalled',
  error: 'it failed',
}

const n1 = (v?: string) => (v ? `${Math.round(Number(v))} Mbps` : '')

/** What an event says, as a sentence, with its category and tone. Unknown events keep their log message. */
export function describe(e: Event): { text: string; category: Category; tone: Tone } {
  const a = e.attrs
  const m = e.message
  const tone: Tone = e.level === 'ERROR' ? 'bad' : e.level === 'WARN' ? 'warn' : 'neutral'
  switch (m) {
    case 'playback started':
      return { text: `Playback started on ${a.media}`, category: 'playback', tone: 'accent' }
    case 'playback ended':
      return { text: `Playback ended after ${duration(Number(a.minutes) * 60)}`, category: 'playback', tone }
    case 'session':
      return { text: `Playing on ${a.media}, ${Math.round(Number(a.ahead_s))} s buffered`, category: 'playback', tone }
    case 'move':
      return { text: `Moving from ${a.from} to ${a.to} because ${switchReasons[a.reason] ?? a.reason}`, category: 'playback', tone: 'warn' }
    case 'switched': {
      const failed = a.reason === 'stall' || a.reason === 'error'
      return {
        text: `Switched from ${a.from} to ${a.to} because ${switchReasons[a.reason] ?? a.reason}`,
        category: 'playback',
        tone: failed ? 'warn' : 'accent',
      }
    }
    case 'striping':
      if (a.connections === '1' && a.why === 'no gain on this node')
        return { text: 'Back to 1 connection: a second didn’t speed up this node', category: 'playback', tone }
      if (a.why) return { text: `Down to ${a.connections} connection${a.connections === '1' ? '' : 's'}: the buffer is full`, category: 'playback', tone }
      return { text: `Opened ${a.connections} connections to catch up with the bitrate`, category: 'playback', tone: 'accent' }
    case 'request refused by the server':
      return {
        text: `Your server refused the request itself on ${a.nodes}, so no node is blamed${a.phase === 'resume' || a.phase === 'start' ? '. The player has to start playback again.' : ''}`,
        category: a.session ? 'playback' : 'browsing',
        tone: 'warn',
      }
    case 'media request forbidden':
      return { text: `Your server denied ${a.node} access to the video`, category: 'playback', tone: 'bad' }
    case 'media request not served':
      return {
        text: `Your server answered ${a.status} for the video on ${a.node}, and the player was told so${a.retry_after ? `. Retry after ${a.retry_after}` : ''}`,
        category: 'playback',
        tone: 'bad',
      }
    case 'stream ended early; the player will re-request':
      return { text: `No node could continue the stream${a.node ? ` after ${a.node}` : ''}. The player will reconnect.`, category: 'playback', tone }
    case 'media attempt failed': {
      const why = a.err === 'stall' ? (a.phase === 'answer' ? 'didn’t answer within 8 s' : 'stopped sending for 4 s') : `failed (${a.err})`
      const after = a.phase === 'transfer' && a.mb ? ` after ${a.mb} MB` : ''
      const pause = a.since_pause_s && Number(a.since_pause_s) < 10 ? ', right after a pause' : ''
      const link = a.link === 'cached' ? ' through a cached stream link' : ''
      return { text: `${a.node} ${why}${after}${link}${pause}`, category: 'playback', tone: 'warn' }
    }
    case 'reconnected':
      return { text: `Reconnected through ${a.node} with ${Math.round(Number(a.ahead_s))} s buffered`, category: 'playback', tone }
    case 'raced':
      return { text: `Tried ${a.nodes} at once. ${a.won} answered first.`, category: 'playback', tone }
    case 'link dropped':
      return { text: `Dropped ${a.node}’s stream link: ${a.why}. It will request a new one.`, category: 'nodes', tone }
    case 'media cache: memory full; downloads wait':
      return { text: `Media cache memory is full (${a.memory_mb} MB). Downloads wait for room.`, category: 'system', tone: 'warn' }
    case 'media cache: disk behind; blocks kept in memory only':
      return { text: 'Disk writes are falling behind. New video stays in memory only.', category: 'system', tone: 'warn' }
    case 'explore':
      return { text: `Speed test started on ${a.node}`, category: 'nodes', tone }
    case 'explored':
      return a.err
        ? { text: `Speed test on ${a.node} failed`, category: 'nodes', tone: 'warn' }
        : { text: `Speed test on ${a.node}: ${n1(a.mbps)}`, category: 'nodes', tone }
    case 'breaker open':
      return { text: `Paused ${a.node} until ${a.until?.slice(0, 5)}`, category: 'nodes', tone: 'bad' }
    case 'exits found':
      return { text: `Found the exit IPs of ${a.nodes} nodes: ${a.exit_ips} different`, category: 'nodes', tone }
    case 'pinged':
      return { text: `Checked ${a.nodes} nodes, ${a.ok} responded`, category: 'nodes', tone }
    case 'nodes refreshed':
      return { text: `Node list updated from ${a.provider}: ${a.nodes} nodes`, category: 'nodes', tone }
    case 'subscription refresh failed; keeping the last good list':
      return { text: `Couldn’t update nodes from ${a.provider}. Using the last list.`, category: 'nodes', tone }
    case 'using cached subscription':
      return { text: `Using the saved node list for ${a.provider}`, category: 'nodes', tone }
    case 'server refused an explored node; pausing exploration for 15 min':
      return { text: 'Your server refused a speed test. Speed tests paused for 15 min.', category: 'nodes', tone }
    case 'primary switched':
      return { text: `Browsing moved from ${a.from || 'none'} to ${a.to}`, category: 'browsing', tone: 'accent' }
    case 'control request failed over':
      return { text: `A browsing request failed on ${a.from} and was sent again through ${a.to}`, category: 'browsing', tone: 'warn' }
    case 'config reloaded':
      return { text: 'Settings reloaded', category: 'system', tone: 'good' }
    case 'config reloaded; listener, upstream, dns and data_dir changes apply after a restart':
      return { text: 'Settings reloaded. Some changes apply after a restart.', category: 'system', tone }
    case 'config reload failed; keeping the current config':
      return { text: 'Couldn’t reload settings. The previous settings are still in use.', category: 'system', tone }
    case 'profile upkeep': {
      const parts = [`${a.checked} confirmed`]
      if (a.unbound !== '0') parts.push(`${a.unbound} no longer on the server`)
      if (a.rebound !== '0') parts.push(`${a.rebound} found again`)
      if (a.unresolved !== '0') parts.push(`${a.unresolved} not found`)
      return { text: `Checked watch history against the server: ${parts.join(', ')}`, category: 'system', tone: a.unresolved !== '0' ? 'warn' : tone }
    }
    case 'profile upkeep failed':
      return { text: `Couldn’t check watch history against the server: ${a.err}`, category: 'system', tone: 'warn' }
    case 'profile entry rebound':
      return { text: `Found ${a.item} again under its new ID`, category: 'system', tone: 'good' }
    case 'profile server changed; checking every entry':
      return { text: 'Your server changed. Checking every watch history entry against it.', category: 'system', tone: 'warn' }
    case 'embolt started':
      return { text: `Embolt ${a.version} started`, category: 'system', tone }
  }
  if (m.startsWith('media cache')) return { text: capitalize(m), category: 'system', tone }
  return { text: capitalize(m), category: a.session ? 'playback' : a.node ? 'nodes' : 'system', tone }
}

const capitalize = (s: string) => s.charAt(0).toUpperCase() + s.slice(1)
