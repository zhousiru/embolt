import type { ReactNode } from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useSettings, useStatus } from '#/api/client'
import { duration, terms } from '#/components/copy'
import { Ago, Badge, Panel, Term, quiet } from '#/components/ui'

export const Route = createFileRoute('/_app/settings')({ component: Settings })

function Settings() {
  const { data: s } = useSettings()
  const { data: status } = useStatus()
  if (!s) return null

  return (
    <div className="space-y-6">
      <div>
        <h1 className="text-2xl font-semibold tracking-tight">Settings</h1>
        <p className="mt-1.5 text-sm text-zinc-500">
          The settings in use. To change one, edit config.yaml. Embolt reloads it on its own
          {status?.reloaded && (
            <>
              {' '}
              and last loaded it <Ago iso={status.reloaded} />
            </>
          )}
          .
        </p>
      </div>

      <Panel title="Playback">
        <List>
          <Item label={<Term label="Buffer length" help={terms.buffer.help} />} config="control.read_ahead">
            {duration(s.readAheadSeconds)}
          </Item>
          <Item label={<Term label="Connections per video" help={terms.connections.help} />} config="media.connections">
            Up to {s.connections}
          </Item>
          <Item label={<Term label="Media cache on disk" help={terms.cache.help} />} config="media.cache_mb">
            {s.cacheMB > 0 ? `${s.cacheMB.toLocaleString()} MB` : <Badge>Off</Badge>}
          </Item>
          <Item label={<Term label="Speed test budget" help="The share of each video’s data Embolt may spend testing other nodes" />} config="probes.budget">
            {s.probeBudget > 0 ? `${Math.round(s.probeBudget * 100)}%` : <Badge>Off</Badge>}
          </Item>
          <Item label="Redirects" config="upstream.redirect">
            {s.redirect === 'follow' ? 'Embolt follows them' : 'Passed to the player'}
          </Item>
        </List>
      </Panel>

      <Panel title="Nodes">
        <List>
          <Item label="Pinned browsing node" config="pins.primary">
            {s.pinPrimary || <span className="text-zinc-400">None. Embolt picks.</span>}
          </Item>
          <Item label="Pinned streaming node" config="pins.media">
            {s.pinMedia || <span className="text-zinc-400">None. Embolt picks.</span>}
          </Item>
          {s.inline > 0 && <Item label="Inline proxies" config="proxies">{s.inline}</Item>}
        </List>
        {s.providers.length > 0 && (
          <div className="mt-5 space-y-3">
            {s.providers.map((p) => (
              <div key={p.name} className="rounded-lg bg-zinc-50 px-4 py-3 text-sm dark:bg-zinc-950/40">
                <div className="flex flex-wrap items-baseline justify-between gap-2">
                  <span className="font-medium">{p.name}</span>
                  <span className="text-xs text-zinc-500">
                    {p.nodes} in use{p.filtered > 0 && `, ${p.filtered} filtered out`}
                  </span>
                </div>
                <dl className="mt-2 grid gap-1 text-xs">
                  <Pattern label="Filter" value={p.filter} />
                  <Pattern label="Exclude filter" value={p.excludeFilter} />
                </dl>
              </div>
            ))}
          </div>
        )}
      </Panel>

      <Panel title="Profile">
        <List>
          <Item label={<Term label="Watch history and favorites" help="Where watch progress, favorites and preferences are kept" />} config="profile">
            {s.profile === 'local' ? 'Kept by Embolt' : 'Kept on your server'}
          </Item>
          <Item
            label={<Term label="Series posters in Continue Watching" help="Shows the series poster for episodes that have no image of their own. Needs the profile kept by Embolt." />}
            config="personalization.resume_series_poster"
          >
            {s.resumeSeriesPoster ? (
              s.profile === 'local' ? (
                <Badge tone="good">On</Badge>
              ) : (
                <Badge tone="warn" title="Has no effect unless profile is local">
                  On, not in effect
                </Badge>
              )
            ) : (
              <Badge>Off</Badge>
            )}
          </Item>
        </List>
      </Panel>
    </div>
  )
}

function List({ children }: { children: ReactNode }) {
  return <dl className="divide-y divide-zinc-100 text-sm dark:divide-zinc-800">{children}</dl>
}

function Item({ label, config, children }: { label: ReactNode; config: string; children: ReactNode }) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-1 py-2.5 first:pt-0 last:pb-0">
      <dt>
        <div className="text-zinc-700 dark:text-zinc-300">{label}</div>
        <code className="text-[11px] text-zinc-400">{config}</code>
      </dt>
      <dd className="font-medium tabular-nums">{children}</dd>
    </div>
  )
}

function Pattern({ label, value }: { label: string; value: string }) {
  return (
    <div className="flex gap-3">
      <dt className="w-24 shrink-0 text-zinc-500">{label}</dt>
      <dd className="min-w-0 break-all font-mono text-zinc-600 dark:text-zinc-400">{value || quiet}</dd>
    </div>
  )
}
