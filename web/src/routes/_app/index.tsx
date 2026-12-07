import type { ReactNode } from 'react'
import { Link, createFileRoute } from '@tanstack/react-router'
import { useEvents, useNodes, useSession, useStatus } from '#/api/client'
import type { Limits, Session } from '#/api/types.gen'
import { SessionChart } from '#/components/chart'
import { SessionTable } from '#/components/sessions'
import { bytes, linkModes, percent, terms } from '#/components/copy'
import { Badge, Empty, Health, Left, Meter, NodeLink, Panel, SessionName, State, Stat, Stats, Term, quiet, useNow } from '#/components/ui'

export const Route = createFileRoute('/_app/')({ component: Overview })

const hour = 3_600_000

function Overview() {
  const { data: status } = useStatus()
  const { data: nodes } = useNodes()
  const { data: events } = useEvents()
  const now = useNow(Date.now())
  if (!status) return null
  const paused = (nodes ?? []).filter((n) => n.breakerOpen)
  const working = (nodes ?? []).filter((n) => !n.breakerOpen && n.health === 'up').length
  const primary = nodes?.find((n) => n.id === status.primary?.id)
  const lastHour = (events ?? []).filter((e) => now - Date.parse(e.time) < hour)
  const retried = lastHour.filter((e) => e.message === 'control request failed over').length
  const moved = lastHour.filter((e) => e.message === 'primary switched').length
  const st = status.store
  const asked = st.held + st.upstream
  const links = linkModes[status.links] ?? linkModes.none

  return (
    <div className="space-y-6">
      <Stats>
        <Stat label="Server">{status.upstream}</Stat>
        <Stat label={terms.browsingNode.label} help={terms.browsingNode.help} sub={primary && <Health health={primary.health} />}>
          {status.primary ? <NodeLink {...status.primary} /> : <span className="text-zinc-400">Choosing…</span>}
        </Stat>
        <Stat label="Working nodes" sub={paused.length > 0 ? `${paused.length} paused` : `${status.measured} with a measured speed`}>
          {working}
          <span className="text-zinc-400"> of {status.nodes}</span>
        </Stat>
        <Stat label={terms.speedTest.label} help={terms.speedTest.help}>
          {status.testing ? (
            <NodeLink {...status.testing} />
          ) : status.testsPaused ? (
            <span className="text-amber-600 dark:text-amber-400" title="Your server refused a speed test">
              Paused for <Left iso={status.testsPaused} />
            </span>
          ) : (
            <span className="text-zinc-400">None running</span>
          )}
        </Stat>
      </Stats>

      <section className="space-y-3">
        <h2 className="text-sm font-semibold">Playing now</h2>
        {status.sessions.length === 0 ? (
          <div className="rounded-xl bg-white ring-1 ring-zinc-200/80 dark:bg-zinc-900 dark:ring-zinc-800">
            <Empty title="Nothing playing">Sessions show here when a player starts a video through Embolt.</Empty>
          </div>
        ) : (
          <div className="grid gap-3 lg:grid-cols-2">
            {status.sessions.map((s) => (
              <PlayingCard key={s.key} s={s} limits={status.limits} />
            ))}
          </div>
        )}
      </section>

      <div className="grid gap-6 lg:grid-cols-2">
        <Panel title="Browsing" help="Menus, posters and API calls.">
          <dl className="space-y-3 text-sm">
            <Row label={<Term label="Retried on another node" help="Browsing requests that failed to connect and were sent again through the next fastest node. The player didn’t see an error." />}>
              {retried > 0 ? <Badge tone="warn">{retried} in the last hour</Badge> : <span className="text-zinc-500">None in the last hour</span>}
            </Row>
            <Row label="Browsing node changes">{moved > 0 ? `${moved} in the last hour` : <span className="text-zinc-500">None in the last hour</span>}</Row>
            <Row label={<Term label="Stream links" help={links.help} />}>{links.label}</Row>
          </dl>
          {paused.length > 0 && (
            <div className="mt-5 border-t border-zinc-100 pt-4 dark:border-zinc-800">
              <h3 className="mb-2 flex items-center gap-2 text-xs font-medium text-zinc-500">
                Paused nodes <Badge tone="bad">{paused.length}</Badge>
              </h3>
              <ul className="space-y-1.5 text-sm">
                {paused.slice(0, 5).map((n) => (
                  <li key={n.id} className="flex justify-between gap-4">
                    <NodeLink id={n.id} name={n.name} className="truncate" />
                    <span className="shrink-0 text-xs tabular-nums text-zinc-500">
                      <Left iso={n.openUntil!} /> left
                    </span>
                  </li>
                ))}
              </ul>
              {paused.length > 5 && (
                <Link to="/nodes" className="mt-2 inline-block text-xs text-zinc-500 hover:underline">
                  View all {paused.length} paused nodes
                </Link>
              )}
            </div>
          )}
        </Panel>

        <Panel title={terms.cache.label} help={terms.cache.help}>
          <dl className="space-y-4 text-sm">
            <div>
              <Row label="Memory">
                {bytes(st.memoryBytes)} <span className="text-zinc-400">of {bytes(st.memoryLimit)}</span>
              </Row>
              <div className="mt-1.5">
                <Meter value={st.memoryBytes} max={st.memoryLimit} />
              </div>
            </div>
            <div>
              <Row label="Disk">
                {st.diskLimit > 0 ? (
                  <>
                    {bytes(st.diskBytes)} <span className="text-zinc-400">of {bytes(st.diskLimit)}</span>
                  </>
                ) : (
                  <span className="text-zinc-500">Off</span>
                )}
              </Row>
              {st.diskLimit > 0 && (
                <div className="mt-1.5">
                  <Meter value={st.diskBytes} max={st.diskLimit} tone="neutral" />
                </div>
              )}
            </div>
            <Row label={<Term label={terms.cacheHits.label} help={`${terms.cacheHits.help}, since Embolt started`} />}>
              {asked > 0 ? (
                <>
                  {percent(st.held, asked)} <span className="text-zinc-400">of {asked.toLocaleString()} requests</span>
                </>
              ) : (
                quiet
              )}
            </Row>
          </dl>
        </Panel>
      </div>

      {status.recent.length > 0 && (
        <Panel title="Last 24 hours" flush>
          <SessionTable sessions={status.recent} limits={status.limits} />
        </Panel>
      )}
    </div>
  )
}

function Row({ label, children }: { label: ReactNode; children: ReactNode }) {
  return (
    <div className="flex items-baseline justify-between gap-4">
      <dt className="text-zinc-500">{label}</dt>
      <dd className="text-right font-medium tabular-nums">{children}</dd>
    </div>
  )
}

function PlayingCard({ s, limits }: { s: Session; limits: Limits }) {
  const { data: d } = useSession(s.key)
  return (
    <Link
      to="/sessions/$key"
      params={{ key: s.key }}
      className="block rounded-xl bg-white p-4 ring-1 ring-zinc-200/80 transition-colors hover:ring-zinc-300 dark:bg-zinc-900 dark:ring-zinc-800 dark:hover:ring-zinc-700"
    >
      <div className="flex items-start justify-between gap-3">
        <SessionName s={s} link={false} />
        <State state={s.state} />
      </div>
      <div className="mt-4">
        <SessionChart history={d?.history ?? []} events={d?.events} limits={limits} bitrate={s.bitrateMbps} compact />
      </div>
      <dl className="mt-3 grid grid-cols-3 gap-3 text-sm tabular-nums">
        <Figure label={terms.buffer.label}>{s.aheadSeconds.toFixed(0)} s</Figure>
        <Figure label="Download">
          {s.fetchedMbps.toFixed(1)}
          <span className="text-zinc-400"> / {s.bitrateMbps.toFixed(0)} Mbps</span>
        </Figure>
        <Figure label="Node">
          <span className="block truncate">
            {s.media.name}
            {s.connections > 1 && <span className="ml-1 text-xs text-violet-600 dark:text-violet-400">×{s.connections}</span>}
          </span>
        </Figure>
      </dl>
    </Link>
  )
}

function Figure({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="min-w-0">
      <dt className="text-xs text-zinc-500">{label}</dt>
      <dd className="mt-0.5 font-medium">{children}</dd>
    </div>
  )
}
