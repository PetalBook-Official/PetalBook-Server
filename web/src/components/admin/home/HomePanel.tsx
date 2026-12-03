import { useAdminDashboard } from '@/api/admin'
import { ErrorState, PageFallback } from '@/components/common'
import { tc } from '@/i18n/console'
import { Activity } from './Activity'
import { Attention } from './Attention'
import { Capacity } from './Capacity'
import { Sensitive } from './Sensitive'
import { ServerState } from './ServerState'

// The administration's home. The order is the questions it answers, on every width: is there anything to act on, will
// capacity become a problem, is it being used, were there sensitive actions lately, and (for the site) how is the server.
// Capacity beside Activity, and Sensitive beside the Server, only where the container is wide; one column otherwise.
export function HomePanel() {
  const q = useAdminDashboard()
  if (q.isPending) return <PageFallback />
  if (q.isError || !q.data) return <ErrorState message={tc.dashboard.loadFailed} onRetry={() => void q.refetch()} />
  const d = q.data
  return (
    <div className="grid min-w-0 gap-8" data-slot="home" data-scope={d.scope}>
      <Attention data={d} />
      {(d.capacity || d.activity) && (
        <div className="grid min-w-0 grid-cols-1 gap-8 @min-[56rem]:grid-cols-2" data-slot="home-columns">
          <Capacity data={d} />
          <Activity data={d} />
        </div>
      )}
      {(d.sensitive || d.server) && (
        <div className="grid min-w-0 grid-cols-1 gap-8 @min-[56rem]:grid-cols-2" data-slot="home-columns">
          <Sensitive data={d} />
          <ServerState data={d} />
        </div>
      )}
    </div>
  )
}
