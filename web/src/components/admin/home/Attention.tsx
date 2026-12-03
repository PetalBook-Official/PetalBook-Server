import { Link } from 'react-router'
import { ArrowRight, CircleCheck, TriangleAlert } from 'lucide-react'
import type { Dashboard, DashboardItem, DashboardRef } from '@/api/types'
import { useSession } from '@/api/hooks'
import { can } from '@/lib/access'
import { tc } from '@/i18n/console'
import { relativeTime } from '@/lib/time'
import { useAdminPaths } from '../TenantScope'
import { absoluteDay, countText } from './format'
import { rowPath, viewAllKey, viewAllPath } from './kindLinks'
import { StateTile } from './StateTile'

const td = tc.dashboard.attention
const detailOf = (d: string): string => (td.detail as Record<string, string>)[d] ?? d

function when(kind: DashboardItem['kind'], at: string): string {
  return kind === 'certificateExpiring' || kind === 'tokenExpiring'
    ? td.endsOn(absoluteDay(at.slice(0, 10)))
    : relativeTime(at)
}

function Row({
  kind,
  r,
  to,
  site,
}: {
  kind: DashboardItem['kind']
  r: DashboardRef
  to: string | null
  site: boolean
}) {
  const parts = [
    site && r.tenant ? td.in(r.tenant.name) : '',
    r.detail ? detailOf(r.detail) : '',
    r.at ? when(kind, r.at) : '',
  ].filter(Boolean)
  const body = (
    <>
      <span className="min-w-0 font-medium break-words">{kind === 'mailNotSent' ? detailOf(r.name) : r.name}</span>
      {parts.length > 0 && (
        <span className="min-w-0 text-xs break-words text-muted-foreground">{parts.join(' · ')}</span>
      )}
    </>
  )
  const cls = 'flex min-h-11 min-w-0 flex-col justify-center rounded-md px-2 py-1 text-sm md:min-h-9'
  return (
    <li>
      {to === null ? (
        <div className={cls} data-slot="attention-row">
          {body}
        </div>
      ) : (
        <Link
          to={to}
          className={`${cls} outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring/50`}
          data-slot="attention-row"
        >
          {body}
        </Link>
      )}
    </li>
  )
}

// A card as one row, where the cards are one column (a phone): the problem, its count, the "needs action" mark (an icon,
// and the words for assistive technology) and, when the caller may open its list, an arrow; the whole row is the link.
// The samples are the card's, from two columns up.
function CompactRow({ title, count, to }: { title: string; count: string; to: string | null }) {
  const body = (
    <>
      <TriangleAlert className="size-4 shrink-0 text-destructive" aria-hidden="true" />
      <span className="sr-only">{td.needsAction}: </span>
      <span className="min-w-0 flex-1 font-medium break-words">{title}</span>
      <span className="shrink-0 font-medium tabular-nums" data-slot="compact-count">
        {count}
      </span>
      {to !== null && <ArrowRight className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />}
    </>
  )
  const cls =
    'flex min-h-11 min-w-0 items-center gap-2 rounded-lg border border-l-4 border-l-destructive bg-card px-3 py-2 text-sm forced-colors:border-l-[CanvasText] @xl:hidden'
  return to === null ? (
    <div className={cls} data-slot="attention-compact" data-state="attention">
      {body}
    </div>
  ) : (
    <Link
      to={to}
      className={`${cls} outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring/50`}
      data-slot="attention-compact"
      data-state="attention"
    >
      {body}
    </Link>
  )
}

// What needs acting on, in one card for each kind that has something: a sample, the count and "View all" (a link only
// for whom may open the list); on a phone, one compact row each. With nothing,
// one quiet line, and a muted list of what was looked at (so it never claims more than the caller may check).
export function Attention({ data }: { data: Dashboard }) {
  const { path } = useAdminPaths()
  const me = useSession().data?.user
  const site = data.scope === 'site'
  const { items, checked } = data.attention
  const names = checked.map((k) => td.kinds[k])
  return (
    <section aria-labelledby="home-attention" data-slot="home-attention" className="grid min-w-0 gap-3">
      <h2 id="home-attention" className="text-base font-semibold">
        {td.title}
      </h2>
      {items.length === 0 ? (
        <div
          data-slot="attention-quiet"
          className="flex min-w-0 flex-col gap-1.5 rounded-lg border border-l-4 border-l-border bg-card p-3"
        >
          <p className="flex items-center gap-2 text-sm font-medium">
            <CircleCheck className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
            {checked.length === 0 ? td.checkedNothing : td.nothing}
          </p>
          {names.length > 0 && (
            <p className="text-xs break-words text-muted-foreground" data-slot="attention-checked">
              {td.checked(names.join(' · '))}
            </p>
          )}
        </div>
      ) : (
        <ul
          className="grid min-w-0 grid-cols-1 gap-3 @xl:grid-cols-2 @min-[56rem]:grid-cols-3"
          data-slot="attention-cards"
        >
          {items.map((it) => {
            // The list is linked only for whom may open it.
            const all = can(me, viewAllKey(it.kind, site)) ? viewAllPath(it.kind, site, path) : null
            const title = td.kinds[it.kind]
            const count = countText(it.count, it.more)
            return (
              <li key={it.kind} className="min-w-0" data-kind={it.kind}>
                <CompactRow title={title} count={count} to={all} />
                <div className="hidden h-full min-w-0 @xl:block">
                  <StateTile
                    state="attention"
                    title={title}
                    count={count}
                    slot="attention-card"
                    footer={
                      all !== null && (
                        <Link
                          to={all}
                          className="-mx-1 mt-auto flex min-h-11 items-center justify-between gap-2 rounded-md px-2 text-sm font-medium text-brand outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring/50 md:min-h-9"
                          data-slot="view-all"
                        >
                          {td.viewAll}
                          <ArrowRight className="size-4 shrink-0" aria-hidden="true" />
                        </Link>
                      )
                    }
                  >
                    {it.sample.length > 0 && (
                      <ul className="-mx-1 grid gap-0.5">
                        {it.sample.map((r) => (
                          <Row
                            key={r.id}
                            kind={it.kind}
                            r={r}
                            site={site}
                            to={all === null ? null : rowPath(it.kind, r.id, site, path)}
                          />
                        ))}
                      </ul>
                    )}
                  </StateTile>
                </div>
              </li>
            )
          })}
        </ul>
      )}
    </section>
  )
}
