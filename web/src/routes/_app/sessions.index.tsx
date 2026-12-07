import { createFileRoute } from '@tanstack/react-router'
import { useStatus } from '#/api/client'
import { SessionTable } from '#/components/sessions'
import { Empty, Panel } from '#/components/ui'

export const Route = createFileRoute('/_app/sessions/')({ component: Sessions })

function Sessions() {
  const { data: status } = useStatus()
  if (!status) return null
  const { sessions, recent, limits } = status

  return (
    <div className="space-y-6">
      <Panel title="Playing now" flush>
        {sessions.length === 0 ? (
          <Empty title="Nothing playing">Sessions show here when a player starts a video through Embolt.</Empty>
        ) : (
          <SessionTable sessions={sessions} limits={limits} />
        )}
      </Panel>
      <Panel title="Last 24 hours" flush>
        {recent.length === 0 ? (
          <Empty title="No sessions yet">Sessions show here for 24 hours after they end.</Empty>
        ) : (
          <SessionTable sessions={recent} limits={limits} />
        )}
      </Panel>
    </div>
  )
}
