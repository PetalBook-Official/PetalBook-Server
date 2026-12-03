import { Link } from 'react-router'
import { ArrowRight, CircleCheck } from 'lucide-react'
import type { Dashboard } from '@/api/types'
import { tc } from '@/i18n/console'
import { tsec } from '@/i18n/security'
import { relativeTime } from '@/lib/time'
import { useAdminPaths } from '../TenantScope'

const td = tc.dashboard.sensitive

const kindName = (kind: string): string => (tsec.audit.kinds as Record<string, string>)[kind] ?? kind

// Were there sensitive actions lately: the newest of the audit log's, who did them and in what capacity, and the log
// opened on all of them.
export function Sensitive({ data }: { data: Dashboard }) {
  const { path } = useAdminPaths()
  const s = data.sensitive
  if (!s) return null
  const log = path('audit', 'audit')
  return (
    <section aria-labelledby="home-sensitive" data-slot="home-sensitive" className="grid min-w-0 content-start gap-3">
      <h2 id="home-sensitive" className="text-base font-semibold">
        {td.title}
      </h2>
      {s.items.length === 0 ? (
        <div className="grid min-w-0 gap-1.5 rounded-lg border bg-card p-3" data-slot="sensitive-empty">
          <p className="flex items-center gap-2 text-sm font-medium">
            <CircleCheck className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
            {td.empty}
          </p>
          <Link
            to={log}
            className="flex min-h-11 w-fit items-center rounded-md text-sm font-medium text-brand underline-offset-2 hover:underline focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:outline-none md:min-h-9"
          >
            {td.openLog}
          </Link>
        </div>
      ) : (
        <>
          <ul className="grid min-w-0 divide-y rounded-lg border bg-card" data-slot="sensitive-list">
            {s.items.map((r) => (
              <li key={r.id} className="grid min-w-0 gap-0.5 px-3 py-2" data-kind={r.kind}>
                <span className="min-w-0 text-sm font-medium break-words">{kindName(r.kind)}</span>
                <span className="min-w-0 text-xs break-words text-muted-foreground">
                  {[
                    r.username ? td.by(r.username) : '',
                    r.capacity === 'site_admin' ? td.asSite : r.capacity === 'tenant_admin' ? td.asTenant : '',
                    relativeTime(r.at),
                  ]
                    .filter(Boolean)
                    .join(' · ')}
                </span>
              </li>
            ))}
          </ul>
          <Link
            to={`${log}?sensitive=1`}
            className="-mx-1 flex min-h-11 items-center justify-between gap-2 rounded-md px-2 text-sm font-medium text-brand outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring/50 md:min-h-9"
            data-slot="view-all"
          >
            {s.more ? `${td.viewAll} · ${td.more}` : td.viewAll}
            <ArrowRight className="size-4 shrink-0" aria-hidden="true" />
          </Link>
        </>
      )}
    </section>
  )
}
