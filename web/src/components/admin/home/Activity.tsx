import type { Dashboard } from '@/api/types'
import { tc } from '@/i18n/console'
import { TrendChart } from './TrendChart'

const td = tc.dashboard.activity

const plain = (n: number) => String(n)

function Tile({ label, value, slot, help }: { label: string; value: string; slot: string; help?: string }) {
  return (
    <div data-slot="activity-tile" data-tile={slot} className="min-w-0 rounded-lg border bg-card p-3">
      <dt className="text-xs break-words text-muted-foreground">{label}</dt>
      <dd className="text-xl font-semibold tabular-nums">{value}</dd>
      {help && <p className="text-xs break-words text-muted-foreground">{help}</p>}
    </div>
  )
}

// Is the server used: the people who were active and the changes saved each day for 30 days, what yesterday and the
// last week came to, and the calls made with tokens and through MCP. The counting began on some day: before it a day
// has no value, never a zero.
export function Activity({ data }: { data: Dashboard }) {
  const a = data.activity
  if (!a) return null
  const counted = a.activePeople.some((v) => v !== null) || a.edits.some((v) => v !== null)
  // The last full day is yesterday: the series ends with today, which is not over.
  const yesterday = a.activePeople.at(-2) ?? null
  const week = a.edits.slice(-7).reduce<number>((n, v) => n + (v ?? 0), 0)
  return (
    <section aria-labelledby="home-activity" data-slot="home-activity" className="grid min-w-0 content-start gap-3">
      <h2 id="home-activity" className="text-base font-semibold">
        {td.title}
      </h2>
      <dl className="grid min-w-0 grid-cols-2 gap-3">
        <Tile slot="yesterday" label={td.yesterday} value={yesterday === null ? '—' : String(yesterday)} />
        <Tile slot="edits7" label={td.last7} value={counted ? String(week) : '—'} help={td.editsHelp} />
        <Tile slot="api" label={td.api} value={String(a.apiRequests7d)} />
        <Tile slot="mcp" label={td.mcp} value={String(a.mcpRequests7d)} />
      </dl>
      {counted ? (
        <div className="grid min-w-0 grid-cols-1 gap-3 @min-[56rem]:grid-cols-2" data-slot="chart-row">
          <TrendChart
            slot="activePeople"
            title={td.activePeople}
            days={a.days}
            values={a.activePeople}
            format={plain}
          />
          <TrendChart slot="edits" title={td.edits} days={a.days} values={a.edits} format={plain} />
        </div>
      ) : (
        <p className="text-sm text-muted-foreground" data-slot="activity-empty">
          {td.empty}
        </p>
      )}
    </section>
  )
}
