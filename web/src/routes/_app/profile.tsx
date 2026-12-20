import { createFileRoute } from '@tanstack/react-router'
import { useProfile } from '#/api/client'
import type { ProfileRun, UnboundItem } from '#/api/types.gen'
import { Ago, Badge, Banner, Dot, Empty, Panel, Stat, Stats, Table, quiet, td } from '#/components/ui'

export const Route = createFileRoute('/_app/profile')({ component: Profile })

const pad = (n: number) => String(n).padStart(2, '0')

function Profile() {
  const { data: p } = useProfile()
  if (!p) return null
  if (!p.local)
    return (
      <Panel title="Watch history">
        <Empty title="Kept on your server">
          Set <code>profile: local</code> in config.yaml for Embolt to keep watch history, favorites and preferences itself.
        </Empty>
      </Panel>
    )

  const run = p.run
  return (
    <div className="space-y-6">
      {p.lostConfigs > 0 && (
        <Banner tone="warn" title="User settings are waiting for a player">
          The server changed. Embolt gives the settings saved before to the user who signs in next.
        </Banner>
      )}
      <Stats>
        <Stat label="Entries" help="Items with watch progress, a played mark or a favorite, kept by Embolt">
          {p.entries.toLocaleString()}
        </Stat>
        <Stat label="Identified" help="Entries with a name or provider ID, so Embolt can find them again on another server">
          {p.named.toLocaleString()}
        </Stat>
        <Stat label="Unbound" help="Entries whose items the server no longer has under the ID Embolt knew. Embolt searches for them again every 6 hours.">
          {p.unbound.length.toLocaleString()}
        </Stat>
        <Stat label="Last check" sub={run && <RunSummary run={run} />}>
          {p.running ? 'Running' : run ? <Ago iso={run.finished} /> : quiet}
        </Stat>
      </Stats>

      <Panel
        title="Unbound entries"
        help="Kept with their progress until Embolt finds the same item on the server again. They do not show in your apps meanwhile."
        aside={p.serverChanged && <span>Server changed <Ago iso={p.serverChanged} /></span>}
        flush
      >
        {p.unbound.length === 0 ? (
          <Empty title="Every entry is bound">Entries show here when the server no longer has their items.</Empty>
        ) : (
          <Table head={['Item', 'Watched', 'State', 'Not found because', 'Searched']}>
            {p.unbound.map((it, i) => (
              <tr key={i}>
                <td className={td}>
                  <Title it={it} />
                </td>
                <td className={td}>{it.lastPlayed ? <Ago iso={it.lastPlayed} /> : quiet}</td>
                <td className={td}>
                  <State it={it} />
                </td>
                <td className={`${td} text-zinc-500`}>{it.why || quiet}</td>
                <td className={`${td} text-zinc-500`}>{it.tried ? <Ago iso={it.tried} /> : 'Not yet'}</td>
              </tr>
            ))}
          </Table>
        )}
      </Panel>
    </div>
  )
}

function RunSummary({ run }: { run: ProfileRun }) {
  if (run.error) return <span title={run.error}>Failed: {run.error}</span>
  const parts = [`${run.checked} confirmed`]
  if (run.unbound) parts.push(`${run.unbound} unbound`)
  if (run.rebound) parts.push(`${run.rebound} found again`)
  if (run.unresolved) parts.push(`${run.unresolved} not found`)
  return <>{parts.join(', ')}</>
}

function Title({ it }: { it: UnboundItem }) {
  const ep = it.season != null && it.episode != null ? `S${pad(it.season)}E${pad(it.episode)}` : undefined
  const title = it.seriesName || it.name || `Untitled ${it.type.toLowerCase() || 'item'}`
  const detail = it.seriesName ? (ep ? <>{ep}<Dot />{it.name}</> : it.name) : it.year ? String(it.year) : it.type
  return (
    <div className="min-w-0">
      <div className="truncate font-medium">{title}</div>
      {detail && <div className="truncate text-xs text-zinc-500">{detail}</div>}
    </div>
  )
}

function State({ it }: { it: UnboundItem }) {
  return (
    <div className="flex flex-wrap gap-1">
      {it.resume && <Badge tone="accent">In progress</Badge>}
      {it.played && <Badge>Played</Badge>}
      {it.favorite && <Badge tone="warn">Favorite</Badge>}
      {!it.resume && !it.played && !it.favorite && quiet}
    </div>
  )
}
