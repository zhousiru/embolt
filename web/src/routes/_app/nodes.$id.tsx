import { Link, createFileRoute } from '@tanstack/react-router'
import { useLimits, useNode, useStatus } from '#/api/client'
import { duration, failures, healthStates } from '#/components/copy'
import { SessionTable } from '#/components/sessions'
import { Ago, Badge, Banner, Dot, Empty, Health, Left, Panel, PageHeader, Range, Role, Stat, Stats, Table, clock, mbps, td } from '#/components/ui'

export const Route = createFileRoute('/_app/nodes/$id')({ component: NodeDetail })

const kinds: Record<string, string> = {
  ping: 'Latency check',
  passive: 'Playback',
  explore: 'Speed test',
}

function NodeDetail() {
  const { id } = Route.useParams()
  const { data: n } = useNode(id)
  const { data: status } = useStatus()
  const limits = useLimits()
  if (n === null) return <Empty title="Node not found">It may have left your subscription, or a filter now excludes it.</Empty>
  if (!n) return null
  const sessions = (status?.sessions ?? []).filter((s) => s.media.id === id)
  const failure = n.failure && (failures[n.failure] ?? n.failure)

  return (
    <div className="space-y-6">
      <PageHeader
        back={
          <Link to="/nodes" className="hover:text-zinc-900 dark:hover:text-zinc-100">
            ← Nodes
          </Link>
        }
        title={n.name}
        meta={
          <>
            <span className="mr-1.5 inline-flex gap-1">
              <Health health={n.health} paused={n.breakerOpen} />
              {n.roles.map((r) => (
                <Role key={r} role={r} />
              ))}
            </span>
            <span>{n.protocol}</span>
            <Dot />
            <span>{n.provider || 'Inline proxy'}</span>
            <Dot />
            <code className="text-xs">{n.id}</code>
          </>
        }
      />

      {n.breakerOpen && n.openUntil ? (
        <Banner tone="bad" title={`Paused until ${clock(n.openUntil)}`}>
          {failure ? `${failure}. ` : ''}Embolt won’t use this node for <Left iso={n.openUntil} />.{' '}
          {n.backoffSeconds >= 600
            ? 'If it fails again after that, it pauses for another 10 min.'
            : `If it fails again after that, the pause doubles to ${duration(Math.min(n.backoffSeconds * 2, 600))}.`}
        </Banner>
      ) : (
        n.health === 'down' && (
          <Banner tone="warn" title={failure || 'Last request failed'}>
            {healthStates.down.help}
          </Banner>
        )
      )}

      <Stats>
        <Stat label="Speed" help="Average download speed through this node, from playback and speed tests">
          <Range e={n.rateMbps} unit="Mbps" />
        </Stat>
        <Stat label="Latency" help="Average round trip to your server through this node">
          <Range e={n.rttMs} unit="ms" />
        </Stat>
        <Stat label="Last measured">{n.sampled ? <Ago iso={n.sampled} /> : <span className="text-zinc-400">Never</span>}</Stat>
        <Stat label="Pause length" help="After 3 failures in a row, or 1 denial, Embolt pauses a node for 30 s. Each new failure doubles it, up to 10 min.">
          {n.breakerOpen ? (
            <span className="text-rose-600 dark:text-rose-400">{duration(n.backoffSeconds)}</span>
          ) : (
            <span className="text-zinc-400">Not paused</span>
          )}
        </Stat>
      </Stats>

      {sessions.length > 0 && (
        <Panel title="Playing on this node" flush>
          <SessionTable sessions={sessions} limits={limits} />
        </Panel>
      )}

      <Panel title="Recent measurements" flush>
        {n.samples.length === 0 ? (
          <Empty title="No measurements yet">Latency checks, playback and speed tests show here as they happen.</Empty>
        ) : (
          <Table head={['When', 'Source', 'Speed', 'First byte', 'Result']}>
            {n.samples.map((s, i) => (
              <tr key={i}>
                <td className={`${td} text-zinc-500`}>
                  <Ago iso={s.time} />
                </td>
                <td className={td}>{kinds[s.kind] ?? s.kind}</td>
                <td className={td}>{s.mbps ? mbps(s.mbps) : '—'}</td>
                <td className={td}>{s.ttfbMs ? `${s.ttfbMs.toFixed(0)} ms` : '—'}</td>
                <td className={td}>
                  {s.error ? (
                    <Badge tone={s.error === 'denied' ? 'bad' : 'warn'}>{failures[s.error] ?? s.error}</Badge>
                  ) : (s.status ?? 0) >= 400 ? (
                    <Badge title="Your server answered with an error. This doesn’t count against the node.">HTTP {s.status}</Badge>
                  ) : (
                    <Badge tone="good">Succeeded</Badge>
                  )}
                </td>
              </tr>
            ))}
          </Table>
        )}
      </Panel>
    </div>
  )
}
