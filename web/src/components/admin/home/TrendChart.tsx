import { useId, useSyncExternalStore } from 'react'
import { absoluteDay } from './format'
import { tc } from '@/i18n/console'

const tch = tc.dashboard.chart

const KEY = 'pb.admin.chartsAsTable'

// Whether the charts are shown as tables: one choice for all of them, kept in this browser only. The listeners are the
// charts on the page, so switching one switches every chart.
const listeners = new Set<() => void>()
function read(): boolean {
  try {
    return localStorage.getItem(KEY) === '1'
  } catch {
    return false
  }
}
let memory: boolean | null = null
const snapshot = () => (memory ??= read())
function setAsTable(on: boolean) {
  memory = on
  try {
    localStorage.setItem(KEY, on ? '1' : '0')
  } catch {
    // The choice holds until the page is closed.
  }
  for (const l of listeners) l()
}
const subscribe = (l: () => void) => {
  listeners.add(l)
  return () => void listeners.delete(l)
}
// For tests: forget what was read, so the next chart reads the storage again.
export function resetChartChoice() {
  memory = null
}

const W = 300
const H = 64
const PAD = 4

// A day's value as a drawing: contiguous days are one area and one line; a day without a value (null) breaks them, so
// a gap is never drawn as a zero.
function segments(values: (number | null)[]): { x: number; y: number }[][] {
  const known = values.filter((v): v is number => v !== null)
  if (known.length === 0) return []
  const lo = Math.min(...known)
  const hi = Math.max(...known)
  const span = hi - lo || 1
  const x = (i: number) => (values.length > 1 ? (i / (values.length - 1)) * W : W / 2)
  // A flat series sits in the middle rather than on the floor.
  const y = (v: number) => (hi === lo ? H / 2 : H - PAD - ((v - lo) / span) * (H - 2 * PAD))
  const out: { x: number; y: number }[][] = []
  let cur: { x: number; y: number }[] = []
  values.forEach((v, i) => {
    if (v === null) {
      if (cur.length) out.push(cur)
      cur = []
    } else cur.push({ x: x(i), y: y(v) })
  })
  if (cur.length) out.push(cur)
  return out
}

// One series over 30 days: a line and a faint area in the brand colour (inline SVG, no chart library, 64 px tall), the
// lowest, highest and latest values as text beside it (one under another where the chart is narrow, as three in a
// row are), and a switch that turns the drawing into a table of the same days. The drawing has a text summary for a
// reader that cannot see it.
export function TrendChart({
  title,
  days,
  values,
  format,
  slot,
}: {
  title: string
  days: string[]
  values: (number | null)[]
  format: (n: number) => string
  slot: string
}) {
  const asTable = useSyncExternalStore(subscribe, snapshot, () => false)
  const id = useId()
  const known = values.map((v, i) => ({ v, i })).filter((p): p is { v: number; i: number } => p.v !== null)
  const lo = known.length ? Math.min(...known.map((p) => p.v)) : null
  const hi = known.length ? Math.max(...known.map((p) => p.v)) : null
  const first = known[0]
  const last = known.at(-1)
  const summary =
    first && last
      ? tch.summary(title, absoluteDay(days[first.i]), absoluteDay(days[last.i]), format(first.v), format(last.v))
      : tch.nothing(title)
  const segs = segments(values)
  return (
    <figure
      data-slot="trend-chart"
      data-chart={slot}
      className="@container/chart m-0 flex min-w-0 flex-col gap-2 rounded-lg border bg-card p-3"
    >
      <div className="flex min-w-0 flex-wrap items-center justify-between gap-x-3 gap-y-1">
        <figcaption className="min-w-0 text-sm font-medium break-words">{title}</figcaption>
        <button
          type="button"
          aria-pressed={asTable}
          aria-controls={id}
          onClick={() => setAsTable(!asTable)}
          className="inline-flex h-11 items-center rounded-md px-2 text-xs text-muted-foreground underline-offset-2 hover:underline focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:outline-none md:h-8"
          data-slot="chart-switch"
        >
          {asTable ? tch.showChart : tch.showTable}
        </button>
      </div>
      <div id={id} className="min-w-0">
        {asTable ? (
          <div className="max-h-64 min-w-0 overflow-auto rounded-md border" data-slot="chart-table">
            <table className="w-full text-xs tabular-nums">
              <caption className="sr-only">{title}</caption>
              <thead className="sticky top-0 bg-card text-left text-muted-foreground">
                <tr>
                  <th scope="col" className="px-2 py-1 font-medium">
                    {tch.day}
                  </th>
                  <th scope="col" className="px-2 py-1 text-right font-medium">
                    {tch.value}
                  </th>
                </tr>
              </thead>
              <tbody>
                {days.map((d, i) => (
                  <tr key={d} className="border-t">
                    <th scope="row" className="px-2 py-1 text-left font-normal">
                      {absoluteDay(d)}
                    </th>
                    <td className="px-2 py-1 text-right">
                      {values[i] === null ? tch.noValue : format(values[i] as number)}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : (
          <div className="text-brand">
            <svg
              viewBox={`0 0 ${W} ${H}`}
              preserveAspectRatio="none"
              role="img"
              aria-label={summary}
              className="block h-16 w-full"
              data-slot="chart-svg"
            >
              {segs.map((seg, i) =>
                seg.length === 1 ? (
                  <circle key={i} cx={seg[0].x} cy={seg[0].y} r="2" fill="currentColor" />
                ) : (
                  <g key={i}>
                    <path
                      d={`M${seg[0].x},${H} ${seg.map((p) => `L${p.x},${p.y}`).join(' ')} L${seg.at(-1)!.x},${H} Z`}
                      fill="currentColor"
                      opacity="0.12"
                    />
                    <path
                      d={`M${seg.map((p) => `${p.x},${p.y}`).join(' L')}`}
                      fill="none"
                      stroke="currentColor"
                      strokeWidth="2"
                      strokeLinejoin="round"
                      vectorEffect="non-scaling-stroke"
                    />
                  </g>
                ),
              )}
            </svg>
          </div>
        )}
      </div>
      {known.length > 0 && !asTable && (
        <dl
          className="grid grid-cols-3 gap-2 text-xs @max-[12rem]/chart:grid-cols-1 @max-[12rem]/chart:gap-0.5"
          data-slot="chart-figures"
        >
          {[
            [tch.min, lo],
            [tch.max, hi],
            [tch.last, last?.v ?? null],
          ].map(([label, v]) => (
            <div
              key={String(label)}
              className="min-w-0 @max-[12rem]/chart:flex @max-[12rem]/chart:items-baseline @max-[12rem]/chart:justify-between @max-[12rem]/chart:gap-2"
            >
              <dt className="text-muted-foreground">{label}</dt>
              <dd className="font-medium break-words tabular-nums">{v === null ? tch.noValue : format(v as number)}</dd>
            </div>
          ))}
        </dl>
      )}
    </figure>
  )
}
