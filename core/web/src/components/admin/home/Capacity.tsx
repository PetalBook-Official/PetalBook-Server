import { Link } from 'react-router'
import { ArrowRight, CircleCheck, TrendingUp } from 'lucide-react'
import type { Dashboard, DashboardPerson } from '@/api/types'
import { useSession } from '@/api/hooks'
import { can } from '@/lib/access'
import { tc } from '@/i18n/console'
import { formatBytes } from '@/lib/bytes'
import { absoluteTime } from '@/lib/time'
import { useAdminPaths } from '../TenantScope'
import { countText, monthOf } from './format'
import { Meter } from './Meter'
import { TrendChart } from './TrendChart'

const td = tc.dashboard.capacity
const plain = (n: number) => String(n)

const meterName = (key: string): string => (td.meters as Record<string, string>)[key] ?? key

const FORMAT: Record<string, (n: number) => string> = {
  bytes: formatBytes,
  heldBytes: formatBytes,
  assetCache: formatBytes,
}

function quotaNames(list: string[]): string {
  return list.map(meterName).join(' · ')
}

function Person({ p, to }: { p: DashboardPerson; to: string | null }) {
  const body = (
    <>
      <span className="min-w-0 font-medium break-words">{p.user.name}</span>
      <span className="min-w-0 text-xs break-words text-muted-foreground">
        {[p.over.length ? td.overFor(quotaNames(p.over)) : '', p.near.length ? td.nearFor(quotaNames(p.near)) : '']
          .filter(Boolean)
          .join(' · ')}
      </span>
    </>
  )
  const cls = 'flex min-h-11 min-w-0 flex-col justify-center rounded-md px-2 py-1 text-sm md:min-h-9'
  return (
    <li>
      {to === null ? (
        <div className={cls} data-slot="marked-person">
          {body}
        </div>
      ) : (
        <Link
          to={to}
          className={`${cls} outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring/50`}
          data-slot="marked-person"
        >
          {body}
        </Link>
      )}
    </li>
  )
}

// Will capacity become a problem: the totals against their limits, the people who are near or over theirs, the growth of
// the last 30 days and, when it is steady and there is a limit to reach, the month it would be reached. Only what the
// caller may read is here.
export function Capacity({ data }: { data: Dashboard }) {
  const { path } = useAdminPaths()
  const me = useSession().data?.user
  const c = data.capacity
  if (!c) return null
  // The people near a limit are listed by the usage page: linked for whom may open it.
  const usage = can(me, 'tenant.usage.read') ? `${path('storage', 'usage')}?near=1` : null
  return (
    <section aria-labelledby="home-capacity" data-slot="home-capacity" className="grid min-w-0 content-start gap-3">
      <h2 id="home-capacity" className="text-base font-semibold">
        {td.title}
      </h2>
      <div className="grid min-w-0 grid-cols-1 gap-3 @xl:grid-cols-2">
        {c.limits.map((l) => (
          <Meter
            key={l.key}
            slot={l.key}
            label={meterName(l.key)}
            used={l.used}
            limit={l.limit}
            state={l.state}
            fmt={FORMAT[l.key] ?? plain}
          />
        ))}
      </div>
      {c.pinned && (
        <p className="text-sm break-words" data-slot="pinned">
          <span className="font-medium">{td.pinned}: </span>
          <span className="tabular-nums text-muted-foreground">
            {td.pinnedValue(formatBytes(c.pinned.used ?? 0), formatBytes(c.pinned.limit))}
          </span>
        </p>
      )}
      {c.diskFreeBytes !== undefined && (
        <p className="text-sm break-words" data-slot="disk">
          <span className="font-medium">{td.disk}: </span>
          <span className="tabular-nums text-muted-foreground">{formatBytes(c.diskFreeBytes)}</span>
        </p>
      )}
      {c.people && (
        <div className="grid min-w-0 gap-1" data-slot="marked-people">
          <h3 className="text-sm font-medium">{td.peopleTitle}</h3>
          {c.people.count === 0 ? (
            <p className="flex items-center gap-2 text-sm text-muted-foreground">
              <CircleCheck className="size-4 shrink-0" aria-hidden="true" />
              {td.nobody}
            </p>
          ) : (
            <>
              <p className="text-xs text-muted-foreground tabular-nums" data-slot="marked-count">
                {countText(c.people.count, c.people.more)}
              </p>
              <ul className="-mx-1 grid gap-0.5">
                {c.people.sample.map((p) => (
                  <Person key={`${p.user.id}:${p.tenant}`} p={p} to={usage} />
                ))}
              </ul>
              {usage !== null && (
                <Link
                  to={usage}
                  className="-mx-1 flex min-h-11 items-center justify-between gap-2 rounded-md px-2 text-sm font-medium text-brand outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring/50 md:min-h-9"
                  data-slot="view-all"
                >
                  {tc.dashboard.attention.viewAll}
                  <ArrowRight className="size-4 shrink-0" aria-hidden="true" />
                </Link>
              )}
            </>
          )}
        </div>
      )}
      {c.projection && (
        <p className="flex items-start gap-2 text-sm break-words" data-slot="projection">
          <TrendingUp className="mt-0.5 size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
          <span>
            <span className="font-medium">{meterName(c.projection.key)}: </span>
            {td.projection(monthOf(c.projection.reachOn))}
          </span>
        </p>
      )}
      {c.series && (
        <div className="grid min-w-0 gap-2" data-slot="growth">
          <h3 className="text-sm font-medium">{td.growth}</h3>
          <div className="grid min-w-0 grid-cols-1 gap-3 @min-[56rem]:grid-cols-3" data-slot="chart-row">
            <TrendChart
              slot="bytes"
              title={td.growthOf(meterName('bytes'))}
              days={c.series.days}
              values={c.series.bytes}
              format={formatBytes}
            />
            <TrendChart
              slot="spaces"
              title={td.growthOf(meterName('spaces'))}
              days={c.series.days}
              values={c.series.spaces}
              format={plain}
            />
            <TrendChart
              slot="people"
              title={td.growthOf(meterName('people'))}
              days={c.series.days}
              values={c.series.people}
              format={plain}
            />
          </div>
        </div>
      )}
      <p className="text-xs text-muted-foreground" data-slot="measured">
        {c.measuredAt ? td.measured(absoluteTime(c.measuredAt)) : td.notMeasured}
      </p>
    </section>
  )
}
