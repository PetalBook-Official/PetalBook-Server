import { Link } from 'react-router'
import { ArrowRight, CircleCheck } from 'lucide-react'
import type { Dashboard, DashboardItem, DashboardRef } from '@/api/types'
import { tc } from '@/i18n/console'
import { relativeTime } from '@/lib/time'
import { useAdminPaths } from '../TenantScope'
import { absoluteDay, countText } from './format'
import { rowPath, viewAllPath } from './kindLinks'
import { StateTile } from './StateTile'

const td = tc.dashboard.attention
const detailOf = (d: string): string => (td.detail as Record<string, string>)[d] ?? d

function when(kind: DashboardItem['kind'], at: string): string {
  return kind === 'certificateExpiring' || kind === 'tokenExpiring'
    ? td.endsOn(absoluteDay(at.slice(0, 10)))
    : relativeTime(at)
}

function Row({ kind, r, to, site }: { kind: DashboardItem['kind']; r: DashboardRef; to: string; site: boolean }) {
  const parts = [
    site && r.tenant ? td.in(r.tenant.name) : '',
    r.detail ? detailOf(r.detail) : '',
    r.at ? when(kind, r.at) : '',
  ].filter(Boolean)
  return (
    <li>
      <Link
        to={to}
        className="flex min-h-11 min-w-0 flex-col justify-center rounded-md px-2 py-1 text-sm outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring/50 md:min-h-9"
        data-slot="attention-row"
      >
        <span className="min-w-0 font-medium break-words">{kind === 'mailNotSent' ? detailOf(r.name) : r.name}</span>
        {parts.length > 0 && (
          <span className="min-w-0 text-xs break-words text-muted-foreground">{parts.join(' · ')}</span>
        )}
      </Link>
    </li>
  )
}

// What needs acting on, in one card for each kind that has something: a sample, the count and "View all". With nothing,
// one quiet line, and a muted list of what was looked at (so it never claims more than the caller may check).
export function Attention({ data }: { data: Dashboard }) {
  const { path } = useAdminPaths()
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
            const all = viewAllPath(it.kind, site, path)
            return (
              <li key={it.kind} className="min-w-0" data-kind={it.kind}>
                <StateTile
                  state="attention"
                  title={td.kinds[it.kind]}
                  count={countText(it.count, it.more)}
                  slot="attention-card"
                  footer={
                    <Link
                      to={all}
                      className="-mx-1 mt-auto flex min-h-11 items-center justify-between gap-2 rounded-md px-2 text-sm font-medium text-brand outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring/50 md:min-h-9"
                      data-slot="view-all"
                    >
                      {td.viewAll}
                      <ArrowRight className="size-4 shrink-0" aria-hidden="true" />
                    </Link>
                  }
                >
                  {it.sample.length > 0 && (
                    <ul className="-mx-1 grid gap-0.5">
                      {it.sample.map((r) => (
                        <Row key={r.id} kind={it.kind} r={r} site={site} to={rowPath(it.kind, r.id, site, path)} />
                      ))}
                    </ul>
                  )}
                </StateTile>
              </li>
            )
          })}
        </ul>
      )}
    </section>
  )
}
