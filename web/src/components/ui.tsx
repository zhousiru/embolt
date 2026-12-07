import { useSyncExternalStore } from 'react'
import type { ReactNode } from 'react'
import { Link } from '@tanstack/react-router'
import type { Estimate, Event, Item, Limits, Session } from '#/api/types.gen'
import { describe, duration, healthStates, roles, sessionStates } from './copy'
import type { Tone } from './copy'

export { duration } from './copy'

export function Panel({
  title,
  aside,
  help,
  flush,
  children,
}: {
  title?: ReactNode
  aside?: ReactNode
  help?: ReactNode
  flush?: boolean
  children: ReactNode
}) {
  return (
    <section className="overflow-hidden rounded-xl bg-white ring-1 ring-zinc-200/80 dark:bg-zinc-900 dark:ring-zinc-800">
      {title && (
        <header className="flex min-h-12 items-center justify-between gap-4 px-5 py-2">
          <div className="min-w-0 py-1">
            <h2 className="text-sm font-semibold">{title}</h2>
            {help && <p className="mt-0.5 text-xs text-zinc-500">{help}</p>}
          </div>
          {aside && <div className="shrink-0 text-sm text-zinc-500">{aside}</div>}
        </header>
      )}
      <div className={flush ? undefined : 'px-5 pb-5'}>{children}</div>
    </section>
  )
}

export function Stats({ children }: { children: ReactNode }) {
  return (
    <div className="overflow-hidden rounded-xl bg-white ring-1 ring-zinc-200/80 dark:bg-zinc-900 dark:ring-zinc-800">
      {/* Each stat draws its left and top border; the -1px margin tucks the outer ones under the clip. */}
      <div className="-mt-px -ml-px flex flex-wrap">{children}</div>
    </div>
  )
}

/** A label that explains itself on hover. */
export function Term({ label, help }: { label: string; help?: string }) {
  if (!help) return <>{label}</>
  return (
    <span title={help} className="cursor-help underline decoration-zinc-300 decoration-dotted underline-offset-2 dark:decoration-zinc-600">
      {label}
    </span>
  )
}

export function Stat({ label, help, children, sub }: { label: string; help?: string; children: ReactNode; sub?: ReactNode }) {
  return (
    <div className="min-w-0 flex-1 basis-40 border-t border-l border-zinc-200/80 px-5 py-4 dark:border-zinc-800">
      <div className="text-xs font-medium text-zinc-500">
        <Term label={label} help={help} />
      </div>
      <div className="mt-1.5 truncate text-lg font-semibold tabular-nums">{children}</div>
      {sub && <div className="mt-1 truncate text-xs text-zinc-500">{sub}</div>}
    </div>
  )
}

const tones: Record<Tone, string> = {
  neutral: 'bg-zinc-100 text-zinc-700 dark:bg-zinc-800 dark:text-zinc-300',
  accent: 'bg-sky-50 text-sky-700 dark:bg-sky-400/10 dark:text-sky-300',
  good: 'bg-emerald-50 text-emerald-700 dark:bg-emerald-400/10 dark:text-emerald-300',
  warn: 'bg-amber-50 text-amber-700 dark:bg-amber-400/10 dark:text-amber-300',
  bad: 'bg-rose-50 text-rose-700 dark:bg-rose-400/10 dark:text-rose-300',
}

export const toneText: Record<Tone, string> = {
  neutral: 'text-zinc-500',
  accent: 'text-sky-600 dark:text-sky-400',
  good: 'text-emerald-600 dark:text-emerald-400',
  warn: 'text-amber-600 dark:text-amber-400',
  bad: 'text-rose-600 dark:text-rose-400',
}

const toneDot: Record<Tone, string> = {
  neutral: 'bg-zinc-300 dark:bg-zinc-600',
  accent: 'bg-sky-500',
  good: 'bg-emerald-500',
  warn: 'bg-amber-500',
  bad: 'bg-rose-500',
}

export function Badge({ tone = 'neutral', title, children }: { tone?: Tone; title?: string; children: ReactNode }) {
  return (
    <span title={title} className={`inline-flex items-center rounded-md px-1.5 py-0.5 text-xs font-medium whitespace-nowrap tabular-nums ${tones[tone]}`}>
      {children}
    </span>
  )
}

export function Role({ role }: { role: string }) {
  const r = roles[role] ?? { label: role, help: '' }
  return (
    <Badge tone="accent" title={r.help || undefined}>
      {r.label}
    </Badge>
  )
}

/** A session's state as of its last step. */
export function State({ state }: { state: string }) {
  const st = sessionStates[state] ?? { label: state, tone: 'neutral' as const, help: '' }
  return (
    <Badge tone={st.tone} title={st.help || undefined}>
      {st.label}
    </Badge>
  )
}

/** A node's health; a paused node shows as paused, whatever its last request did. */
export function Health({ health, paused }: { health: string; paused?: boolean }) {
  if (paused) return <Badge tone="bad" title="Embolt won’t use this node until its pause ends">Paused</Badge>
  const h = healthStates[health] ?? healthStates.untried
  return (
    <Badge tone={h.tone} title={h.help}>
      {h.label}
    </Badge>
  )
}

/** An estimate as its moving average. */
export function Range({ e, unit, digits = 0 }: { e: Estimate; unit: string; digits?: number }) {
  if (!e.measured) return <span className="text-zinc-400 dark:text-zinc-600">Not measured</span>
  return (
    <span className="tabular-nums">
      {e.mean.toFixed(digits)}
      <span className="ml-1 text-xs text-zinc-500">{unit}</span>
    </span>
  )
}

/** A rate's moving average, drawn on a scale shared by its column. */
export function RateBar({ e, scale }: { e: Estimate; scale: number }) {
  if (!e.measured) return <span className="text-zinc-400 dark:text-zinc-600">Not measured</span>
  return (
    <div className="flex items-center gap-3">
      <span className="w-20 shrink-0 tabular-nums">
        {e.mean.toFixed(0)}
        <span className="ml-1 text-xs text-zinc-500">Mbps</span>
      </span>
      <div className="relative h-1.5 w-full min-w-24 rounded-full bg-zinc-100 dark:bg-zinc-800">
        <div className="absolute inset-y-0 left-0 rounded-full bg-sky-500" style={{ width: `${Math.min(e.mean / scale, 1) * 100}%` }} />
      </div>
    </div>
  )
}

/** A value against its limit, as a bar. */
export function Meter({ value, max, tone = 'accent' }: { value: number; max: number; tone?: Tone }) {
  return (
    <div className="h-1.5 w-full overflow-hidden rounded-full bg-zinc-100 dark:bg-zinc-800">
      <div className={`h-full rounded-full ${toneDot[tone]}`} style={{ width: `${max > 0 ? Math.min(value / max, 1) * 100 : 0}%` }} />
    </div>
  )
}

/** Seconds buffered against the buffer's length, with the low-buffer mark; red while the session is behind. */
export function Ahead({ seconds, behind, limits }: { seconds: number; behind: boolean; limits: Limits }) {
  const max = limits.readAheadSeconds
  const low = limits.lowMarkSeconds
  return (
    <div className="flex items-center gap-3">
      <div className="relative h-1.5 w-full min-w-20 overflow-hidden rounded-full bg-zinc-100 dark:bg-zinc-800">
        <div
          className={`h-full rounded-full transition-[width] duration-700 ease-out ${behind ? 'bg-rose-500' : 'bg-emerald-500'}`}
          style={{ width: `${Math.min(seconds / max, 1) * 100}%` }}
        />
        <div className="absolute inset-y-0 w-px bg-zinc-400/70" style={{ left: `${(low / max) * 100}%` }} />
      </div>
      <span className="w-8 shrink-0 text-right text-xs tabular-nums text-zinc-500">{seconds.toFixed(0)} s</span>
    </div>
  )
}

export function Table({ head, children }: { head: ReactNode[]; children: ReactNode }) {
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-sm">
        <thead>
          <tr className="border-y border-zinc-100 bg-zinc-50/60 dark:border-zinc-800 dark:bg-zinc-950/30">
            {head.map((h, i) => (
              <th key={i} className="whitespace-nowrap px-5 py-2 text-left text-xs font-medium text-zinc-500">
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody className="divide-y divide-zinc-100 tabular-nums dark:divide-zinc-800">{children}</tbody>
      </table>
    </div>
  )
}

export const td = 'whitespace-nowrap px-5 py-3 align-middle'

/** Events newest first, as sentences; the log's own fields fold away under each. */
export function EventList({ events, hide = [] }: { events: Event[]; hide?: string[] }) {
  return (
    <ol className="divide-y divide-zinc-100 text-sm dark:divide-zinc-800">
      {events.map((e, i) => {
        const d = describe(e)
        const attrs = Object.entries(e.attrs).filter(([k]) => !hide.includes(k))
        return (
          <li key={`${e.time}-${i}`} className="flex gap-4 px-5 py-3">
            <time className="w-16 shrink-0 pt-px text-xs tabular-nums text-zinc-500" dateTime={e.time} title={new Date(e.time).toLocaleString()}>
              {clock(e.time)}
            </time>
            <span className={`mt-1.5 size-1.5 shrink-0 rounded-full ${toneDot[d.tone]}`} />
            <div className="min-w-0 flex-1">
              <div>{d.text}</div>
              {attrs.length > 0 && (
                <details className="group mt-0.5">
                  <summary className="flex list-none gap-3 text-xs text-zinc-400 select-none">
                    {e.attrs.session && !hide.includes('session') && (
                      <Link to="/sessions/$key" params={{ key: e.attrs.session }} className="text-zinc-500 hover:underline">
                        View session
                      </Link>
                    )}
                    <span className="cursor-pointer hover:text-zinc-600 dark:hover:text-zinc-300">
                      <span className="group-open:hidden">Show details</span>
                      <span className="hidden group-open:inline">Hide details</span>
                    </span>
                  </summary>
                  <div className="mt-1.5 flex flex-wrap gap-1.5">
                    {attrs.map(([k, v]) => (
                      <span key={k} className="rounded bg-zinc-100 px-1.5 py-0.5 font-mono text-[11px] text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400">
                        <span className="text-zinc-400 dark:text-zinc-500">{k}</span> {v}
                      </span>
                    ))}
                  </div>
                </details>
              )}
            </div>
          </li>
        )
      })}
    </ol>
  )
}

const pad = (n: number) => String(n).padStart(2, '0')

/** What a session plays: a show with its episode, or a title and year. The key until the item is known. */
export function itemTitle(s: Session): { title: string; detail?: ReactNode } {
  const it = s.item
  if (!it) return { title: s.key }
  if (it.seriesName) {
    const ep = it.season != null && it.episode != null ? `S${pad(it.season)}E${pad(it.episode)}` : undefined
    return { title: it.seriesName, detail: ep ? <>{ep}<Dot />{it.name}</> : it.name }
  }
  return { title: it.name, detail: it.year ? String(it.year) : undefined }
}

/** The item's image, at its own aspect: an episode still or a poster. */
export function Thumb({ item, className = 'h-10' }: { item?: Item; className?: string }) {
  if (!item?.image) return <div className={`${className} aspect-video shrink-0 rounded-md bg-zinc-100 dark:bg-zinc-800`} />
  return (
    <img
      src={`/api/v1/items/${encodeURIComponent(item.id)}/image`}
      alt=""
      loading="lazy"
      className={`${className} w-auto shrink-0 rounded-md bg-zinc-100 object-cover ring-1 ring-black/5 dark:bg-zinc-800 dark:ring-white/5`}
    />
  )
}

/** A session's thumbnail and title, linked to its page unless link is false; children go on the line below. */
export function SessionName({ s, link = true, children }: { s: Session; link?: boolean; children?: ReactNode }) {
  const { title, detail } = itemTitle(s)
  return (
    <div className="flex min-w-0 items-center gap-3">
      <Thumb item={s.item} />
      <div className="min-w-0">
        {link ? (
          <Link to="/sessions/$key" params={{ key: s.key }} title={s.key} className="block truncate font-medium hover:underline">
            {title}
          </Link>
        ) : (
          <div title={s.key} className="truncate font-medium">
            {title}
          </div>
        )}
        {(detail || children) && (
          <div className="truncate text-xs text-zinc-500">
            {detail}
            {detail && children && <Dot />}
            {children}
          </div>
        )}
      </div>
    </div>
  )
}

export const NodeLink = ({ id, name, className = '' }: { id: string; name: string; className?: string }) => (
  <Link to="/nodes/$id" params={{ id }} className={`hover:underline ${className}`}>
    {name}
  </Link>
)

export function PageHeader({ back, title, meta, media }: { back?: ReactNode; title: ReactNode; meta?: ReactNode; media?: ReactNode }) {
  return (
    <div className="flex items-center gap-4">
      {media}
      <div className="min-w-0">
        {back && <div className="mb-1 text-sm text-zinc-500">{back}</div>}
        <h1 className="truncate text-2xl font-semibold tracking-tight">{title}</h1>
        {meta && <div className="mt-1.5 flex flex-wrap items-center gap-x-0.5 gap-y-1 text-sm text-zinc-500">{meta}</div>}
      </div>
    </div>
  )
}

/** An empty state: what will show here, and when. */
export function Empty({ title, children }: { title?: string; children?: ReactNode }) {
  return (
    <div className="px-5 py-10 text-center">
      {title && <p className="text-sm font-medium text-zinc-700 dark:text-zinc-300">{title}</p>}
      {children && <p className={`text-sm text-zinc-400 dark:text-zinc-500 ${title ? 'mt-1' : ''}`}>{children}</p>}
    </div>
  )
}

/** A notice across the page: what happened, and what to do. */
export function Banner({ tone, title, children }: { tone: 'warn' | 'bad' | 'accent'; title: string; children?: ReactNode }) {
  const ring = { warn: 'ring-amber-200 dark:ring-amber-400/30', bad: 'ring-rose-200 dark:ring-rose-400/30', accent: 'ring-sky-200 dark:ring-sky-400/30' }[tone]
  return (
    <div className={`flex gap-3 rounded-xl px-5 py-3.5 text-sm ring-1 ${tones[tone]} ${ring}`}>
      <span className={`mt-1.5 size-1.5 shrink-0 rounded-full ${toneDot[tone]}`} />
      <div>
        <p className="font-medium">{title}</p>
        {children && <p className="mt-0.5 opacity-80">{children}</p>}
      </div>
    </div>
  )
}

/** A separator drawn, not typed, so it never lands in a selection or a copy. */
export const Dot = () => (
  <span aria-hidden className="mx-1.5 inline-block size-[3px] shrink-0 rounded-full bg-current align-middle opacity-40" />
)

export const quiet = <span className="text-zinc-400 dark:text-zinc-600">—</span>

export const mbps = (x: number, digits = 1) => `${x.toFixed(digits)} Mbps`

/** How long a session has run, or ran. */
export const length = (s: Session) => duration(((s.ended ? Date.parse(s.ended) : Date.now()) - Date.parse(s.started)) / 1000)

export const clock = (iso: string) => new Date(iso).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false })

const ago = (iso: string, now: number) => {
  const s = Math.max(0, Math.round((now - Date.parse(iso)) / 1000))
  if (s < 10) return 'Just now'
  if (s < 60) return `${s} s ago`
  if (s < 3600) return `${Math.round(s / 60)} min ago`
  if (s < 86400) return `${Math.round(s / 3600)} h ago`
  const d = Math.round(s / 86400)
  return `${d} day${d === 1 ? '' : 's'} ago`
}

const until = (iso: string, now: number) => {
  const s = Math.max(0, Math.round((Date.parse(iso) - now) / 1000))
  return s < 60 ? `${s} s` : duration(s)
}

// One shared one-second clock: streams send only on change, so relative
// times tick on their own.
const ticks = new Set<() => void>()
let clock1s: ReturnType<typeof setInterval> | undefined
function onTick(f: () => void) {
  ticks.add(f)
  clock1s ??= setInterval(() => ticks.forEach((g) => g()), 1_000)
  return () => {
    ticks.delete(f)
    if (ticks.size === 0) clock1s = void clearInterval(clock1s)
  }
}

export const useNow = (fallback: number) =>
  useSyncExternalStore(onTick, () => Math.floor(Date.now() / 1000) * 1000, () => fallback)

/** Time since iso, kept current: "3 min ago". */
export function Ago({ iso }: { iso: string }) {
  const now = useNow(Date.parse(iso))
  return <span title={new Date(iso).toLocaleString()}>{ago(iso, now)}</span>
}

/** Time left until iso, kept current: "2 min". */
export function Left({ iso }: { iso: string }) {
  const now = useNow(Date.parse(iso))
  return <span title={`Until ${new Date(iso).toLocaleString()}`}>{until(iso, now)}</span>
}
