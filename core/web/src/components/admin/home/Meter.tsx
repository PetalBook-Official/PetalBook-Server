import { CircleAlert, TriangleAlert } from 'lucide-react'
import type { MeterState } from '@/api/types'
import { tc } from '@/i18n/console'

const td = tc.dashboard.capacity

// A total against its limit: "8.1 GB of 10 GB (81 %)" always printed, then "near limit" or "over limit" in words with
// its own icon and a border, and a bar that is only the picture of it. A total with no limit has the number alone.
export function Meter({
  label,
  used,
  limit,
  state,
  fmt,
  slot,
}: {
  label: string
  used: number
  limit: number | null
  state: MeterState
  fmt: (n: number) => string
  slot: string
}) {
  // A limit of 0 is a limit (nothing is allowed): read as "used of 0", its bar full once anything is used.
  const pct = limit === null ? null : limit > 0 ? Math.round((used / limit) * 100) : used > 0 ? 100 : 0
  return (
    <div
      data-slot="meter"
      data-meter={slot}
      data-state={state === 'ok' ? undefined : state}
      className={`flex min-w-0 flex-col gap-1.5 rounded-lg border border-l-4 bg-card p-3 break-words ${state === 'ok' ? 'border-l-border' : 'border-l-destructive forced-colors:border-l-[CanvasText]'}`}
    >
      <div className="flex min-w-0 flex-wrap items-baseline justify-between gap-x-3 gap-y-0.5">
        <span className="text-sm font-medium">{label}</span>
        {state !== 'ok' && (
          <span className="flex items-center gap-1 text-xs font-medium text-destructive" data-slot="meter-state">
            {state === 'over' ? (
              <CircleAlert className="size-4" aria-hidden="true" />
            ) : (
              <TriangleAlert className="size-4" aria-hidden="true" />
            )}
            {state === 'over' ? td.over : td.near}
          </span>
        )}
      </div>
      <p className="text-xs text-muted-foreground tabular-nums" data-slot="meter-reading">
        {limit === null || pct === null
          ? td.noLimit(fmt(used))
          : limit === 0
            ? td.readingOfNone(fmt(used), fmt(limit))
            : td.reading(fmt(used), fmt(limit), pct)}
      </p>
      {pct !== null && (
        <div
          role="meter"
          aria-label={label}
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={Math.min(pct, 100)}
          className="h-1.5 w-full overflow-hidden rounded-full bg-muted"
        >
          <div
            className={`h-full rounded-full ${state === 'ok' ? 'bg-brand' : 'bg-destructive'}`}
            style={{ width: `${Math.min(pct, 100)}%` }}
          />
        </div>
      )}
    </div>
  )
}
