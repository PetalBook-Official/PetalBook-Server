import { lang } from '@/i18n'

const dayFmt = new Intl.DateTimeFormat(lang, { month: 'short', day: 'numeric', timeZone: 'UTC' })
const monthFmt = new Intl.DateTimeFormat(lang, { year: 'numeric', month: 'long', timeZone: 'UTC' })

// "Dec 3": a day as the series name it (YYYY-MM-DD, UTC).
export function absoluteDay(day: string): string {
  const t = Date.parse(`${day}T00:00:00Z`)
  return Number.isNaN(t) ? day : dayFmt.format(t)
}

// "March 2027": the month a projection reaches its limit in.
export function monthOf(day: string): string {
  const t = Date.parse(`${day}T00:00:00Z`)
  return Number.isNaN(t) ? day : monthFmt.format(t)
}

// A count that may have been cut where it was read: "99+" for a list that has more than it counted.
export const countText = (n: number, more: boolean): string => (more ? `${n - 1}+` : String(n))
