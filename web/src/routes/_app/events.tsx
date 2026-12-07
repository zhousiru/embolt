import { useState } from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useEvents } from '#/api/client'
import { categories, describe } from '#/components/copy'
import type { Category } from '#/components/copy'
import { Empty, EventList, Panel } from '#/components/ui'

export const Route = createFileRoute('/_app/events')({ component: Events })

function Events() {
  const { data } = useEvents()
  const [category, setCategory] = useState<Category | 'all'>('all')
  const [problems, setProblems] = useState(false)
  const events = (data ?? []).filter((e) => {
    const d = describe(e)
    return (category === 'all' || d.category === category) && (!problems || d.tone === 'warn' || d.tone === 'bad')
  })

  return (
    <Panel
      title="Activity"
      help="What Embolt did and why, newest first. Keeps the last 500 entries."
      aside={
        <div className="flex flex-wrap items-center justify-end gap-3">
          <label className="flex items-center gap-1.5 text-xs">
            <input type="checkbox" checked={problems} onChange={(e) => setProblems(e.target.checked)} className="accent-zinc-900 dark:accent-zinc-100" />
            Problems only
          </label>
          <div className="flex rounded-md bg-zinc-100 p-0.5 dark:bg-zinc-800">
            {categories.map((c) => (
              <button
                key={c.id}
                onClick={() => setCategory(c.id)}
                className={`rounded px-2.5 py-1 text-xs font-medium transition-colors ${
                  c.id === category ? 'bg-white text-zinc-900 shadow-sm dark:bg-zinc-700 dark:text-zinc-100' : 'text-zinc-500 hover:text-zinc-900 dark:hover:text-zinc-100'
                }`}
              >
                {c.label}
              </button>
            ))}
          </div>
        </div>
      }
      flush
    >
      <div className="border-t border-zinc-100 dark:border-zinc-800">
        {events.length === 0
          ? data && (
              <Empty title={problems ? 'No problems' : 'No activity'}>
                {category === 'all' && !problems ? 'Activity shows here as Embolt works.' : 'Try another filter.'}
              </Empty>
            )
          : <EventList events={events} />}
      </div>
    </Panel>
  )
}
