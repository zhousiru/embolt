import { Fragment, useState } from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useNodes, useSettings } from '#/api/client'
import type { Node } from '#/api/types.gen'
import { failures } from '#/components/copy'
import { Ago, Empty, Health, Left, NodeLink, Panel, RateBar, Role, Table, td } from '#/components/ui'

export const Route = createFileRoute('/_app/nodes/')({ component: Nodes })

/** Groups in the order Embolt picks from; the API lists nodes in that order. */
const groups: { id: string; label: string; help: string; has: (n: Node) => boolean }[] = [
  { id: 'up', label: 'Working', help: 'Embolt picks from these first, fastest first.', has: (n) => !n.breakerOpen && n.health === 'up' },
  { id: 'untried', label: 'Not tried', help: 'Used when no working node is fast enough.', has: (n) => !n.breakerOpen && n.health === 'untried' },
  { id: 'down', label: 'Failing', help: 'Their last request failed. Used only when nothing else is left.', has: (n) => !n.breakerOpen && n.health === 'down' },
  { id: 'paused', label: 'Paused', help: 'Not used until their pause ends. Each failure doubles the pause, up to 10 min.', has: (n) => n.breakerOpen },
]

function Nodes() {
  const { data } = useNodes()
  const { data: settings } = useSettings()
  const [filter, setFilter] = useState('')
  const nodes = data ?? []
  const q = filter.toLowerCase()
  const shown = nodes.filter((n) => [n.name, n.protocol, n.provider].some((f) => f.toLowerCase().includes(q)))
  const scale = Math.max(1, ...nodes.filter((n) => n.rateMbps.measured).map((n) => n.rateMbps.mean))
  const filtered = (settings?.filtered ?? []).filter((f) => f.name.toLowerCase().includes(q))

  return (
    <div className="space-y-6">
      <Panel
        title={
          <>
            Nodes <span className="ml-1 font-normal text-zinc-400">{nodes.length}</span>
          </>
        }
        help="Listed in the order Embolt picks them for video."
        aside={
          <input
            type="search"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            placeholder="Search nodes"
            aria-label="Search nodes"
            className="w-44 rounded-md bg-zinc-100 px-3 py-1.5 text-sm text-zinc-900 outline-none placeholder:text-zinc-400 focus:ring-2 focus:ring-sky-500/40 sm:w-64 dark:bg-zinc-800 dark:text-zinc-100"
          />
        }
        flush
      >
        {shown.length === 0 ? (
          data &&
          (q ? (
            <Empty title="No nodes match your search">Try a name, protocol or provider.</Empty>
          ) : (
            <Empty title="No nodes yet">Nodes show here once Embolt loads your subscriptions.</Empty>
          ))
        ) : (
          <Table head={['Node', 'Status', 'Speed', 'Latency', 'Last measured']}>
            {groups.map((g) => {
              const rows = shown.filter(g.has)
              if (rows.length === 0) return null
              return (
                <Fragment key={g.id}>
                  <tr className="bg-zinc-50/60 dark:bg-zinc-950/30">
                    <td colSpan={5} className="px-5 py-2 text-xs">
                      <span className="font-medium text-zinc-700 dark:text-zinc-300">
                        {g.label} <span className="font-normal text-zinc-400">{rows.length}</span>
                      </span>
                      <span className="ml-2 text-zinc-500">{g.help}</span>
                    </td>
                  </tr>
                  {rows.map((n) => (
                    <NodeRow key={n.id} n={n} scale={scale} />
                  ))}
                </Fragment>
              )
            })}
          </Table>
        )}
      </Panel>

      {(settings?.filtered.length ?? 0) > 0 && (
        <Panel
          title={
            <>
              Filtered out <span className="ml-1 font-normal text-zinc-400">{settings!.filtered.length}</span>
            </>
          }
          help="Your filter or exclude-filter left these out. Embolt never uses them."
          flush
        >
          <details className="group border-t border-zinc-100 dark:border-zinc-800">
            <summary className="cursor-pointer list-none px-5 py-3 text-sm text-zinc-500 select-none hover:text-zinc-900 dark:hover:text-zinc-100">
              <span className="group-open:hidden">Show filtered nodes</span>
              <span className="hidden group-open:inline">Hide filtered nodes</span>
            </summary>
            <ul className="grid gap-x-6 gap-y-1 px-5 pb-4 text-sm text-zinc-500 sm:grid-cols-2 lg:grid-cols-3">
              {filtered.map((f) => (
                <li key={`${f.provider}/${f.name}`} className="truncate" title={`From ${f.provider}`}>
                  {f.name}
                </li>
              ))}
            </ul>
          </details>
        </Panel>
      )}
    </div>
  )
}

function NodeRow({ n, scale }: { n: Node; scale: number }) {
  return (
    <tr className="hover:bg-zinc-50 dark:hover:bg-zinc-800/40">
      <td className={td}>
        <div className="flex items-center gap-2">
          <NodeLink id={n.id} name={n.name} className={`font-medium ${n.breakerOpen ? 'text-zinc-400' : ''}`} />
          {n.roles.map((r) => (
            <Role key={r} role={r} />
          ))}
        </div>
      </td>
      <td className={td}>
        <div className="flex items-center gap-2">
          <Health health={n.health} paused={n.breakerOpen} />
          {n.breakerOpen && n.openUntil ? (
            <span className="text-xs text-zinc-500">
              <Left iso={n.openUntil} /> left
            </span>
          ) : (
            n.failure && <span className="text-xs text-zinc-500">{failures[n.failure] ?? n.failure}</span>
          )}
        </div>
      </td>
      <td className={`${td} w-64`}>
        <RateBar e={n.rateMbps} scale={scale} />
      </td>
      <td className={td}>{n.rttMs.measured ? `${n.rttMs.mean.toFixed(0)} ms` : <span className="text-zinc-400 dark:text-zinc-600">Not measured</span>}</td>
      <td className={`${td} text-zinc-500`}>{n.sampled ? <Ago iso={n.sampled} /> : <span className="text-zinc-400">Never</span>}</td>
    </tr>
  )
}
