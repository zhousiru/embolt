import type { File } from '#/api/types.gen'
import { bytes, terms } from './copy'
import { Badge, Left, Term } from './ui'

/**
 * A file as a player's seek bar: what the cache holds of it, in memory or on
 * disk alone, where each player reads, and the stretch a speed test reads.
 */
export function FileMap({ file, bitrate }: { file: File; bitrate: number }) {
  const size = file.size > 0 ? file.size : Math.max(1, ...file.spans.map((s) => s.to), ...file.regions.map((r) => r.ahead))
  const pct = (b: number) => `${Math.min(100, Math.max(0, (b / size) * 100))}%`
  const width = (from: number, to: number) => `${Math.max(0.25, ((to - from) / size) * 100)}%`
  const held = file.spans.reduce((n, s) => n + s.to - s.from, 0)
  const memory = file.spans.filter((s) => !s.disk).reduce((n, s) => n + s.to - s.from, 0)
  const playing = file.regions.filter((r) => r.playing)
  const earlier = file.regions.length - playing.length
  const secs = (b: number) => (bitrate > 0 ? (b * 8) / (bitrate * 1e6) : 0)
  const mmss = (b: number) => {
    const s = Math.round(secs(b))
    const h = Math.floor(s / 3600)
    const m = Math.floor((s % 3600) / 60)
    return h ? `${h}:${String(m).padStart(2, '0')}:${String(s % 60).padStart(2, '0')}` : `${m}:${String(s % 60).padStart(2, '0')}`
  }

  return (
    <div className="space-y-3">
      <div className="relative h-8">
        <div className="absolute inset-x-0 top-3 h-2.5 overflow-hidden rounded-full bg-zinc-100 dark:bg-zinc-800">
          {file.spans.map((s, i) => (
            <div
              key={i}
              className={`absolute inset-y-0 ${s.disk ? 'bg-zinc-300 dark:bg-zinc-600' : 'bg-sky-400 dark:bg-sky-500'}`}
              style={{ left: pct(s.from), width: width(s.from, s.to) }}
            />
          ))}
          {file.test && (
            <div
              className="absolute inset-y-0 min-w-1.5 bg-violet-500"
              style={{ left: pct(file.test.from), width: width(file.test.from, file.test.to) }}
              title="A speed test is downloading this part through another node"
            />
          )}
        </div>
        {file.regions.map((r, i) => (
          <div
            key={i}
            className="absolute top-0 -ml-1.5 flex flex-col items-center"
            style={{ left: pct(r.at) }}
            title={r.playing ? `Playing at ${mmss(r.at)}, ${mmss(r.ahead - r.at)} buffered` : `Earlier position at ${mmss(r.at)}. Its video stays cached.`}
          >
            <span className={`size-3 rounded-full ring-2 ring-white dark:ring-zinc-900 ${r.playing ? 'bg-emerald-500' : 'bg-zinc-400'}`} />
            <span className={`h-4 w-px ${r.playing ? 'bg-emerald-500' : 'bg-zinc-400'}`} />
          </div>
        ))}
      </div>

      <div className="flex flex-wrap items-center justify-between gap-x-6 gap-y-2 text-xs text-zinc-500">
        <div className="flex flex-wrap gap-x-4 gap-y-1">
          <Key swatch="size-2.5 rounded-sm bg-sky-400 dark:bg-sky-500" label="In memory" />
          <Key swatch="size-2.5 rounded-sm bg-zinc-300 dark:bg-zinc-600" label="On disk" />
          <Key swatch="size-2.5 rounded-full bg-emerald-500" label="Playing" />
          {earlier > 0 && <Key swatch="size-2.5 rounded-full bg-zinc-400" label="Earlier position" />}
          {file.test && <Key swatch="size-2.5 rounded-sm bg-violet-500" label="Speed test" />}
        </div>
        <span className="tabular-nums">
          <Term label="Cached" help={terms.cache.help} /> {bytes(held)}
          {file.size > 0 && <> of {bytes(file.size)}</>}
          {held > 0 && <> · {bytes(memory)} in memory</>}
        </span>
      </div>

      <div className="flex flex-wrap items-center gap-2 text-xs text-zinc-500">
        <Badge tone={file.connections > 1 ? 'accent' : 'neutral'} title={terms.connections.help}>
          {file.connections} connection{file.connections === 1 ? '' : 's'}
        </Badge>
        {file.noStripeUntil && (
          <span>
            Extra connections didn’t help on this node. Using 1 connection for <Left iso={file.noStripeUntil} />.
          </span>
        )}
        {earlier > 0 && (
          <span>
            {earlier} earlier position{earlier === 1 ? '' : 's'} cached. Seeking back plays at once.
          </span>
        )}
      </div>
    </div>
  )
}

function Key({ swatch, label }: { swatch: string; label: string }) {
  return (
    <span className="inline-flex items-center gap-1.5">
      <span className={swatch} />
      {label}
    </span>
  )
}
