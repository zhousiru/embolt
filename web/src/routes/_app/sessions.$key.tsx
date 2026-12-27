import { Link, createFileRoute } from '@tanstack/react-router'
import { useLimits, useSession } from '#/api/client'
import { ChartKey, SessionChart } from '#/components/chart'
import { terms } from '#/components/copy'
import { FileMap } from '#/components/filemap'
import { Dot, Empty, EventList, NodeLink, Panel, PageHeader, State, Stat, Stats, Thumb, duration, itemTitle, length, mbps } from '#/components/ui'

export const Route = createFileRoute('/_app/sessions/$key')({ component: SessionDetail })

function SessionDetail() {
  const { key } = Route.useParams()
  const { data: d } = useSession(key)
  const limits = useLimits()
  if (d === null) return <Empty title="Session not found">It ended more than 24 hours ago, or Embolt restarted since.</Empty>
  if (!d) return null
  const s = d.session
  const name = s ? itemTitle(s) : { title: key }
  const playing = s && !s.ended

  return (
    <div className="space-y-6">
      <PageHeader
        back={
          <Link to="/sessions" className="hover:text-zinc-900 dark:hover:text-zinc-100">
            ← Sessions
          </Link>
        }
        media={s?.item?.image && <Thumb item={s.item} className="h-20" />}
        title={name.title}
        meta={
          <>
            {name.detail && (
              <>
                <span className="text-zinc-700 dark:text-zinc-300">{name.detail}</span>
                <Dot />
              </>
            )}
            {s && <span>{mbps(s.bitrateMbps, 0)}</span>}
            <span className="ml-2">
              <State state={s?.state ?? 'ended'} />
            </span>
          </>
        }
      />

      {s && (
        <Stats>
          {s.ended ? (
            <Stat label="Length">{length(s)}</Stat>
          ) : (
            <Stat label={terms.buffer.label} help={terms.buffer.help}>
              {s.aheadSeconds.toFixed(0)} s
            </Stat>
          )}
          {playing && (
            <Stat label={terms.download.label} help={terms.download.help} sub={`Needs ${mbps(s.bitrateMbps, 0)}`}>
              {mbps(s.fetchedMbps)}
            </Stat>
          )}
          <Stat
            label={terms.streamingNode.label}
            help={terms.streamingNode.help}
            sub={s.nodeMbps > 0 ? `Usually ${mbps(s.nodeMbps, 0)}` : undefined}
          >
            <NodeLink {...s.media} />
          </Stat>
          <Stat label={terms.failovers.label} help={terms.failovers.help}>
            {s.failovers || <span className="text-zinc-400">None</span>}
          </Stat>
          <Stat label={terms.exitIPs.label} help={terms.exitIPs.help} sub={limits && limits.exitIPs > 0 ? `Up to ${limits.exitIPs} in 15 min` : undefined}>
            {s.exitIPs || <span className="text-zinc-400">None</span>}
          </Stat>
          <Stat label={terms.atRisk.label} help={terms.atRisk.help}>
            {s.lowSeconds >= 1 ? <span className="text-rose-600 dark:text-rose-400">{duration(s.lowSeconds)}</span> : <span className="text-zinc-400">None</span>}
          </Stat>
        </Stats>
      )}

      {playing && d.files.length > 0 && (
        <Panel title="File" help="What Embolt has downloaded of this video, and where the player is.">
          <div className="space-y-6">
            {d.files.map((f, i) => (
              <FileMap key={i} file={f} bitrate={s.bitrateMbps} />
            ))}
          </div>
        </Panel>
      )}

      {s && (
        <Panel title={s.ended ? 'Last 10 minutes played' : 'Last 10 minutes'}>
          <SessionChart history={d.history} events={d.events} limits={limits} bitrate={s.bitrateMbps} />
          <div className="mt-4">
            <ChartKey />
          </div>
        </Panel>
      )}

      <Panel title="Activity" flush>
        <div className="border-t border-zinc-100 dark:border-zinc-800">
          {d.events.length === 0 ? (
            <Empty title="No activity yet">Node switches, speed tests and connection changes show here.</Empty>
          ) : (
            <EventList events={d.events} hide={['session']} />
          )}
        </div>
      </Panel>
    </div>
  )
}
