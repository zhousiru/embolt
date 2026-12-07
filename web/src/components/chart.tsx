import { useLayoutEffect, useRef, useState } from 'react'
import type { Event, Limits, Point } from '#/api/types.gen'
import { describe } from './copy'
import { clock } from './ui'

const span = 10 * 60_000 // ms shown: the server keeps 10 min of steps
const gapAfter = 6_000 // ms between steps that breaks the line: the session was idle

/** The width of the element, kept current. */
function useWidth() {
  const ref = useRef<HTMLDivElement>(null)
  const [width, setWidth] = useState(0)
  useLayoutEffect(() => {
    const el = ref.current
    if (!el) return
    const ro = new ResizeObserver(([e]) => setWidth(e.contentRect.width))
    ro.observe(el)
    return () => ro.disconnect()
  }, [])
  return [ref, width] as const
}

/** An SVG path through the points, broken where steps are missing. */
function line(pts: Point[], x: (p: Point) => number, y: (p: Point) => number) {
  let d = ''
  pts.forEach((p, i) => {
    const gap = i === 0 || Date.parse(p.at) - Date.parse(pts[i - 1].at) > gapAfter
    d += `${gap ? 'M' : 'L'}${x(p).toFixed(1)},${y(p).toFixed(1)}`
  })
  return d
}

/** The same path closed down to base, for an area fill. */
function area(pts: Point[], x: (p: Point) => number, y: (p: Point) => number, base: number) {
  const runs: Point[][] = []
  pts.forEach((p, i) => {
    if (i === 0 || Date.parse(p.at) - Date.parse(pts[i - 1].at) > gapAfter) runs.push([])
    runs[runs.length - 1].push(p)
  })
  return runs
    .map((r) => `${line(r, x, y)}L${x(r[r.length - 1]).toFixed(1)},${base}L${x(r[0]).toFixed(1)},${base}Z`)
    .join('')
}

/** Spans of steps that used the same number of connections, broken where steps are missing. */
function connRuns(pts: Point[]) {
  const runs: { from: number; to: number; conns: number }[] = []
  pts.forEach((p, i) => {
    const t = Date.parse(p.at)
    const last = runs[runs.length - 1]
    const gap = i === 0 || t - Date.parse(pts[i - 1].at) > gapAfter
    if (last && !gap) last.to = t
    if (!last || gap || last.conns !== p.conns) runs.push({ from: t, to: t, conns: p.conns })
  })
  return runs.filter((r) => r.conns > 0 && r.to > r.from)
}

/** A round axis top at or above x. */
function nice(x: number) {
  const steps = [10, 20, 30, 60, 90, 120, 180, 240, 300, 500, 1000]
  return steps.find((s) => s >= x) ?? Math.ceil(x / 1000) * 1000
}

interface Marker {
  t: number
  kind: 'switch' | 'test' | 'denied'
  label: string
}

/** Node switches, denials and speed tests, from the session's events. */
function markers(events: Event[]): Marker[] {
  return events.flatMap((e): Marker[] => {
    const t = Date.parse(e.time)
    if (e.message === 'switched') return [{ t, kind: 'switch', label: describe(e).text }]
    if (e.message === 'explored') return [{ t, kind: 'test', label: describe(e).text }]
    if (e.message === 'media request forbidden') return [{ t, kind: 'denied', label: describe(e).text }]
    return []
  })
}

const markClass = { switch: 'stroke-amber-500', test: 'stroke-zinc-400 dark:stroke-zinc-500', denied: 'stroke-rose-500' }

/**
 * A session's last 10 minutes: the buffer against the low-buffer mark and,
 * unless compact, the download rate against the bitrate, and the connections
 * the download used. Switches, denials and speed tests are marked; hovering
 * reads off a step.
 */
export function SessionChart({
  history,
  events = [],
  limits,
  bitrate,
  compact,
}: {
  history: Point[]
  events?: Event[]
  limits: Limits
  bitrate: number
  compact?: boolean
}) {
  const [ref, width] = useWidth()
  const [hover, setHover] = useState<number>()

  const end = history.length ? Date.parse(history[history.length - 1].at) : Date.now()
  const start = end - span
  const pts = history.filter((p) => Date.parse(p.at) >= start)
  const marks = markers(events).filter((m) => m.t >= start && m.t <= end + 2_000)

  const left = compact ? 0 : 40
  const w = Math.max(0, width - left)
  const bufH = compact ? 48 : 140
  const rateTop = bufH + 20
  const rateH = compact ? 0 : 64
  const connTop = rateTop + rateH + 12
  const connMax = Math.max(2, ...pts.map((p) => p.conns))
  const connH = compact ? 0 : 6 + connMax * 6
  const plotH = compact ? bufH : connTop + connH
  const height = compact ? bufH : plotH + 20

  const bufMax = nice(Math.max(limits.readAheadSeconds, ...pts.map((p) => p.ahead)))
  const rateMax = Math.max(bitrate * 1.5, ...pts.map((p) => p.mbps), 1) * 1.05
  const x = (p: Point | number) => left + ((typeof p === 'number' ? p : Date.parse(p.at)) - start) / span * w
  const yBuf = (p: Point | number) => bufH - (Math.min(typeof p === 'number' ? p : p.ahead, bufMax) / bufMax) * (bufH - 2)
  const yRate = (p: Point | number) => rateTop + rateH - ((typeof p === 'number' ? p : p.mbps) / rateMax) * rateH

  const at = hover === undefined ? undefined : pts[hover]
  const near = at && marks.find((m) => Math.abs(x(m.t) - x(at)) < 6)

  function move(e: React.PointerEvent<SVGSVGElement>) {
    if (!pts.length) return
    const t = start + ((e.clientX - e.currentTarget.getBoundingClientRect().left - left) / w) * span
    let best = 0
    pts.forEach((p, i) => {
      if (Math.abs(Date.parse(p.at) - t) < Math.abs(Date.parse(pts[best].at) - t)) best = i
    })
    setHover(best)
  }

  return (
    <div ref={ref} className="relative">
      {width > 0 && (
        <svg width={width} height={height} className="block overflow-visible" onPointerMove={move} onPointerLeave={() => setHover(undefined)}>
          {!compact && (
            <g className="fill-zinc-400 text-[11px] tabular-nums dark:fill-zinc-500">
              <text x={0} y={10}>{bufMax} s</text>
              <text x={0} y={yBuf(limits.lowMarkSeconds) + 4}>{limits.lowMarkSeconds} s</text>
              <text x={0} y={rateTop + 10}>{Math.round(rateMax)}</text>
              <text x={0} y={rateTop + 22}>Mbps</text>
              <text x={0} y={connTop + connH - 2}>Conn.</text>
              <text x={left} y={height - 2}>10 min ago</text>
              <text x={left + w / 2} y={height - 2} textAnchor="middle">5 min ago</text>
              <text x={left + w} y={height - 2} textAnchor="end">{clock(new Date(end).toISOString())}</text>
            </g>
          )}
          <line x1={left} x2={left + w} y1={bufH} y2={bufH} className="stroke-zinc-200 dark:stroke-zinc-800" />
          <line x1={left} x2={left + w} y1={yBuf(limits.lowMarkSeconds)} y2={yBuf(limits.lowMarkSeconds)} strokeDasharray="4 3" className="stroke-rose-400/70" />
          <path d={area(pts, x, yBuf, bufH)} className="fill-sky-500/15" />
          <path d={line(pts, x, yBuf)} fill="none" strokeWidth={1.5} strokeLinejoin="round" className="stroke-sky-500" />
          {!compact && (
            <>
              <line x1={left} x2={left + w} y1={rateTop + rateH} y2={rateTop + rateH} className="stroke-zinc-200 dark:stroke-zinc-800" />
              <line x1={left} x2={left + w} y1={yRate(bitrate)} y2={yRate(bitrate)} strokeDasharray="4 3" className="stroke-zinc-400/70" />
              <path d={line(pts, x, yRate)} fill="none" strokeWidth={1.5} strokeLinejoin="round" className="stroke-emerald-500" />
              {connRuns(pts).flatMap((r, i) =>
                Array.from({ length: r.conns }, (_, k) => (
                  <rect
                    key={`${i}-${k}`}
                    x={x(r.from)}
                    width={Math.max(1, x(r.to) - x(r.from))}
                    y={connTop + connH - (k + 1) * 6}
                    height={4}
                    rx={1}
                    className={k === 0 ? 'fill-zinc-200 dark:fill-zinc-800' : 'fill-violet-400 dark:fill-violet-500'}
                  />
                )),
              )}
            </>
          )}
          {marks.map((m, i) => (
            <line
              key={i}
              x1={x(m.t)}
              x2={x(m.t)}
              y1={0}
              y2={plotH}
              strokeDasharray={m.kind === 'test' ? '2 3' : undefined}
              className={markClass[m.kind]}
            />
          ))}
          {at && (
            <g>
              <line x1={x(at)} x2={x(at)} y1={0} y2={plotH} className="stroke-zinc-300 dark:stroke-zinc-600" />
              <circle cx={x(at)} cy={yBuf(at)} r={3} className="fill-sky-500" />
              {!compact && <circle cx={x(at)} cy={yRate(at)} r={3} className="fill-emerald-500" />}
            </g>
          )}
        </svg>
      )}
      {at && (
        <div
          className="pointer-events-none absolute top-0 z-10 rounded-md bg-white px-2.5 py-1.5 text-xs whitespace-nowrap tabular-nums shadow-md ring-1 ring-zinc-200 dark:bg-zinc-800 dark:ring-zinc-700"
          style={x(at) > width / 2 ? { right: width - x(at) + 8 } : { left: x(at) + 8 }}
        >
          <div className="text-zinc-500">{clock(at.at)}</div>
          <div>
            <span className="text-sky-600 dark:text-sky-400">{at.ahead.toFixed(0)} s</span> buffered
          </div>
          <div>
            <span className="text-emerald-600 dark:text-emerald-400">{at.mbps.toFixed(1)} Mbps</span> download
          </div>
          {at.conns > 1 && (
            <div>
              <span className="text-violet-600 dark:text-violet-400">{at.conns}</span> connections
            </div>
          )}
          {near && <div className={`mt-1 ${near.kind === 'denied' ? 'text-rose-600 dark:text-rose-400' : 'text-amber-600 dark:text-amber-400'}`}>{near.label}</div>}
        </div>
      )}
      {!pts.length && <p className="absolute inset-0 flex items-center justify-center text-xs text-zinc-400">Data appears a few seconds after playback starts</p>}
    </div>
  )
}

/** The chart's key, for the full chart. */
export function ChartKey() {
  const item = (swatch: string, label: string) => (
    <span className="inline-flex items-center gap-1.5">
      <span className={swatch} />
      {label}
    </span>
  )
  return (
    <div className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-zinc-500">
      {item('h-0.5 w-3 rounded bg-sky-500', 'Buffer')}
      {item('h-0.5 w-3 rounded bg-emerald-500', 'Download rate')}
      {item('w-3 border-t border-dashed border-zinc-400', 'Bitrate')}
      {item('w-3 border-t border-dashed border-rose-400', 'Low buffer')}
      {item('h-1 w-3 rounded-sm bg-violet-400', 'Extra connection')}
      {item('h-3 w-0.5 bg-amber-500', 'Node switch')}
      {item('h-3 w-0.5 bg-rose-500', 'Access denied')}
      {item('h-3 border-l border-dashed border-zinc-400', 'Speed test')}
    </div>
  )
}
