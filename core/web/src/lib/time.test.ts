import { describe, expect, it } from 'vitest'
import { lang } from '@/i18n'
import { absoluteTime, shortDate } from './time'

// The formats are made once; what they write must be what toLocaleString writes with the same options.
describe('the kept date formats', () => {
  const days = ['2026-03-04T05:06:07Z', '2025-12-31T23:59:59Z', '2026-11-30T10:00:00Z']
  it('write the date and time as toLocaleString does', () => {
    for (const iso of days) expect(absoluteTime(iso)).toBe(new Date(iso).toLocaleString(lang, { hourCycle: 'h23' }))
    expect(absoluteTime('not a date')).toBe('')
  })
  it('write a short date with the year only in another year', () => {
    const now = new Date('2026-06-01T00:00:00Z')
    for (const iso of days) {
      const d = new Date(iso)
      const options: Intl.DateTimeFormatOptions =
        d.getFullYear() === now.getFullYear()
          ? { month: 'long', day: 'numeric' }
          : { year: 'numeric', month: 'long', day: 'numeric' }
      expect(shortDate(d, now)).toBe(d.toLocaleDateString(lang, options))
    }
  })
})
