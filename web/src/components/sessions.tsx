import type { Limits, Session } from '#/api/types.gen'
import { terms } from './copy'
import { Ago, Ahead, NodeLink, SessionName, State, Table, Term, duration, length, quiet, td } from './ui'

/** Sessions playing, or ended ones with when they ended. */
export function SessionTable({ sessions, limits }: { sessions: Session[]; limits: Limits }) {
  const ended = sessions.length > 0 && sessions.every((s) => s.ended)
  return (
    <Table
      head={[
        'Session',
        ended ? 'Ended' : 'Status',
        <Term label={terms.streamingNode.label} help={terms.streamingNode.help} />,
        ...(ended ? [] : [<Term label={terms.buffer.label} help={terms.buffer.help} />]),
        'Length',
        <Term label={terms.failovers.label} help={terms.failovers.help} />,
        <Term label={terms.atRisk.label} help={terms.atRisk.help} />,
      ]}
    >
      {sessions.map((s) => (
        <tr key={`${s.key}-${s.ended ?? ''}`}>
          <td className={`${td} max-w-80`}>
            <SessionName s={s} />
          </td>
          <td className={td}>
            {s.ended ? (
              <span className="text-zinc-500">
                <Ago iso={s.ended} />
              </span>
            ) : (
              <State state={s.state} />
            )}
          </td>
          <td className={td}>
            <NodeLink {...s.media} />
            {s.connections > 1 && <span className="ml-1.5 text-xs text-violet-600 dark:text-violet-400">×{s.connections}</span>}
          </td>
          {!ended && (
            <td className={`${td} w-48`}>
              <Ahead seconds={s.aheadSeconds} behind={s.state === 'risk' || s.state === 'low'} limits={limits} />
            </td>
          )}
          <td className={td}>{length(s)}</td>
          <td className={td}>{s.failovers || quiet}</td>
          <td className={td}>
            {s.lowSeconds >= 1 ? <span className="text-rose-600 dark:text-rose-400">{duration(s.lowSeconds)}</span> : quiet}
          </td>
        </tr>
      ))}
    </Table>
  )
}
