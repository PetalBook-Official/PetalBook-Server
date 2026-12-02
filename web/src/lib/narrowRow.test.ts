import { describe, expect, it } from 'vitest'
import type { PageSummary } from '@/api/types'
import { t } from '@/i18n'
import { fitChips, narrowRow } from './narrowRow'

const page = (over: Partial<PageSummary> = {}): PageSummary =>
  ({
    id: 'p1',
    label: 'Plan',
    title: 'Plan',
    untitled: false,
    folder: 'Work/2026',
    tags: ['a', 'b'],
    source: [],
    updated: '2026-11-30T10:00:00Z',
    ...over,
  }) as PageSummary

describe('narrowRow', () => {
  it('names the folder only where the list spans folders', () => {
    expect(narrowRow({ kind: 'page', page: page() }, true).folder).toBe('Work/2026')
    expect(narrowRow({ kind: 'page', page: page() }, false).folder).toBeUndefined()
    expect(narrowRow({ kind: 'page', page: page({ folder: '' }) }, true).folder).toBeUndefined()
  })

  it('keeps the title, the date, the optional subtitle, and tags before sources', () => {
    const m = narrowRow({ kind: 'page', page: page({ subtitle: 'sub', source: ['电影'] }) }, true)
    expect(m).toMatchObject({ key: 'p:p1', title: 'Plan', date: '2026-11-30T10:00:00Z', subtitle: 'sub' })
    expect(m.chips).toEqual([
      { kind: 'tag', text: 'a' },
      { kind: 'tag', text: 'b' },
      { kind: 'source', text: '电影' },
    ])
    expect(narrowRow({ kind: 'page', page: page() }, true).subtitle).toBeUndefined()
  })

  it('shows an untitled page by its first line, marked, and a blank one by the blank name', () => {
    expect(narrowRow({ kind: 'page', page: page({ label: 'first line', untitled: true }) }, false)).toMatchObject({
      title: 'first line',
      untitled: true,
    })
    expect(narrowRow({ kind: 'page', page: page({ label: '' }) }, false).title).toBe(t.list.blankPage)
  })

  it('gives a folder its name, its count and the time of its newest page', () => {
    const folder = { path: 'A/B', name: 'B', total: 3, updated: '2026-11-01T00:00:00Z' } as never
    const m = narrowRow({ kind: 'folder', folder }, true)
    expect(m).toMatchObject({ key: 'f:A/B', kind: 'folder', title: 'B', note: t.ftable.pages(3) })
    expect(m.folder).toBeUndefined()
    expect(m.date).toBe('2026-11-01T00:00:00Z')
  })
})

describe('fitChips', () => {
  it('shows all of them when they fit, and everything, uncapped, on a line that was never laid out', () => {
    expect(fitChips([40, 40, 40], 128, [], 4, 8, 20)).toEqual({ shown: 3 })
    expect(fitChips([40, 40, 40], 0, [], 4, 8, 20)).toEqual({ shown: 3 })
    expect(fitChips([], 100, [], 4, 8, 20)).toEqual({ shown: 0 })
  })
  it('leaves room for the "+n" and always keeps one', () => {
    expect(fitChips([40, 40, 40], 110, [], 4, 8, 20)).toEqual({ shown: 2 })
    expect(fitChips([40, 40, 40], 100, [], 4, 8, 20)).toEqual({ shown: 1 })
  })
  it('reserves the folder and the gap after it: the chips get only what is left of the line', () => {
    // 200 of line, a folder of 60 and its gap of 8: 132 left, so three chips of 40 (128) fit, four do not.
    expect(fitChips([40, 40, 40], 200, [60], 4, 8, 20)).toEqual({ shown: 3 })
    expect(fitChips([40, 40, 40, 40], 200, [60], 4, 8, 20)).toEqual({ shown: 2 })
    // Without a folder all four fit in 172, exactly their widths and gaps.
    expect(fitChips([40, 40, 40, 40], 172, [], 4, 8, 20)).toEqual({ shown: 4 })
  })
  it('shows two of six chips and leaves room for "+4" on a phone, by their natural widths', () => {
    // The widths a 320px phone gives: a line of 214 with a folder of 70, chips of 40–60 each.
    expect(fitChips([52, 44, 60, 40, 48, 56], 214, [70], 4, 8, 24)).toEqual({ shown: 2 })
  })
  it('holds a very long first chip to the room left, with and without the "+n"', () => {
    expect(fitChips([400], 200, [], 4, 8, 20)).toEqual({ shown: 1, cap: 200 })
    expect(fitChips([400, 30], 200, [], 4, 8, 20)).toEqual({ shown: 1, cap: 176 })
    expect(fitChips([400, 30], 200, [60], 4, 8, 20)).toEqual({ shown: 1, cap: 108 })
    // A first chip that fits alone with its "+n" is not capped.
    expect(fitChips([90, 40], 120, [], 4, 8, 20)).toEqual({ shown: 1 })
  })
})
