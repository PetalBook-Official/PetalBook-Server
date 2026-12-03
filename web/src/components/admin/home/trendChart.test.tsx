// @vitest-environment jsdom
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { tc } from '@/i18n/console'
import { installDomShims } from '@/testing/harness'
import { absoluteDay } from './format'
import { resetChartChoice, TrendChart } from './TrendChart'

// The chart is inline SVG: a line and a faint area, the lowest, highest and latest values as text, a text summary for a
// reader who cannot see it, gaps for days without a value, and a switch to a table of the same days that is remembered.

beforeAll(installDomShims)
const days = ['2026-11-01', '2026-11-02', '2026-11-03', '2026-11-04', '2026-11-05']
let host: HTMLElement
let root: Root
beforeEach(() => {
  localStorage.clear()
  resetChartChoice()
  host = document.createElement('div')
  document.body.append(host)
  root = createRoot(host)
})
afterEach(async () => {
  await act(async () => root.unmount())
  host.remove()
})
const draw = (values: (number | null)[], title = 'Changes') =>
  act(async () => {
    root.render(<TrendChart title={title} days={days} values={values} format={(n) => `${n} x`} slot="t" />)
  })
const svg = () => host.querySelector('svg')!
const sw = () => host.querySelector<HTMLButtonElement>('[data-slot="chart-switch"]')!

describe('the trend chart', () => {
  it('draws a line and a faint area without a chart library, and says what it shows in words', async () => {
    await draw([1, 3, 2, 5, 4])
    expect(svg().getAttribute('role')).toBe('img')
    expect(svg().getAttribute('preserveAspectRatio')).toBe('none')
    expect(svg().getAttribute('aria-label')).toBe(
      tc.dashboard.chart.summary('Changes', absoluteDay(days[0]), absoluteDay(days[4]), '1 x', '4 x'),
    )
    const paths = svg().querySelectorAll('path')
    expect(paths).toHaveLength(2)
    expect(paths[0].getAttribute('opacity')).toBe('0.12')
    expect(paths[1].getAttribute('stroke')).toBe('currentColor')
    expect(paths[1].getAttribute('vector-effect')).toBe('non-scaling-stroke')
    // The lowest, highest and latest are text beside it, not inside the drawing.
    expect(svg().querySelector('text')).toBeNull()
    expect(host.querySelector('[data-slot="chart-figures"]')!.textContent).toBe(
      `${tc.dashboard.chart.min}1 x${tc.dashboard.chart.max}5 x${tc.dashboard.chart.last}4 x`,
    )
    expect(host.querySelector('figure figcaption')!.textContent).toBe('Changes')
  })

  it('breaks the line at a day without a value: a gap is never a zero', async () => {
    await draw([2, 4, null, 3, 5])
    // Two stretches, each an area and a line.
    expect(svg().querySelectorAll('g')).toHaveLength(2)
    expect(svg().querySelectorAll('path')).toHaveLength(4)
    // A lone day is a dot, and nothing at all is said so.
    await draw([null, 4, null, null, null])
    expect(svg().querySelectorAll('circle')).toHaveLength(1)
    await draw([null, null, null, null, null])
    expect(svg().querySelectorAll('path, circle')).toHaveLength(0)
    expect(svg().getAttribute('aria-label')).toBe(tc.dashboard.chart.nothing('Changes'))
    expect(host.querySelector('[data-slot="chart-figures"]')).toBeNull()
  })

  it('turns into a table of the same days with a caption, says "no record" for a gap, and remembers the choice', async () => {
    await draw([2, null, 3, 5, 4])
    expect(sw().getAttribute('aria-pressed')).toBe('false')
    expect(sw().textContent).toBe(tc.dashboard.chart.showTable)
    await act(async () => sw().click())
    expect(sw().getAttribute('aria-pressed')).toBe('true')
    expect(sw().textContent).toBe(tc.dashboard.chart.showChart)
    const table = host.querySelector('table')!
    expect(table.querySelector('caption')!.textContent).toBe('Changes')
    const rows = [...table.querySelectorAll('tbody tr')].map((r) => [...r.children].map((c) => c.textContent))
    expect(rows).toEqual([
      [absoluteDay(days[0]), '2 x'],
      [absoluteDay(days[1]), tc.dashboard.chart.noValue],
      [absoluteDay(days[2]), '3 x'],
      [absoluteDay(days[3]), '5 x'],
      [absoluteDay(days[4]), '4 x'],
    ])
    expect(host.querySelector('svg')).toBeNull()
    expect(localStorage.getItem('pb.admin.chartsAsTable')).toBe('1')
    // A chart drawn later (another visit) starts as a table, and the switch goes back.
    await act(async () => root.unmount())
    resetChartChoice()
    root = createRoot(host)
    await draw([1, 2, 3, 4, 5])
    expect(host.querySelector('table')).not.toBeNull()
    await act(async () => sw().click())
    expect(host.querySelector('svg')).not.toBeNull()
    expect(localStorage.getItem('pb.admin.chartsAsTable')).toBe('0')
  })

  it('draws a quiet day as a zero, not a gap, and counts it as the lowest', async () => {
    await draw([3, 0, 0, 2, 0])
    // One stretch: an area and a line, unbroken.
    expect(svg().querySelectorAll('g')).toHaveLength(1)
    expect(svg().querySelectorAll('path')).toHaveLength(2)
    expect(host.querySelector('[data-slot="chart-figures"]')!.textContent).toBe(
      `${tc.dashboard.chart.min}0 x${tc.dashboard.chart.max}3 x${tc.dashboard.chart.last}0 x`,
    )
    // Before counting began is no record; after it, a quiet day is 0.
    await draw([null, null, 0, 0, 0])
    expect(svg().querySelectorAll('g')).toHaveLength(1)
    await act(async () => sw().click())
    const cells = [...host.querySelectorAll('tbody td')].map((c) => c.textContent)
    expect(cells).toEqual([tc.dashboard.chart.noValue, tc.dashboard.chart.noValue, '0 x', '0 x', '0 x'])
  })

  it('has a switch that is at least 44 px tall on a phone', async () => {
    await draw([1, 2, 3, 4, 5])
    expect(sw().className).toContain('h-11')
  })
})
