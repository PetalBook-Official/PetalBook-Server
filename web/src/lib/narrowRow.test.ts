import { describe, expect, it } from 'vitest'
import type { PageSummary } from '@/api/types'
import { t } from '@/i18n'
import { chipsThatFit, narrowRow } from './narrowRow'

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

describe('chipsThatFit', () => {
  it('shows all of them when they fit, and everything in a box that was never measured', () => {
    expect(chipsThatFit([40, 40, 40], 130, 4, 20)).toBe(3)
    expect(chipsThatFit([40, 40, 40], 0, 4, 20)).toBe(3)
    expect(chipsThatFit([], 100, 4, 20)).toBe(0)
  })
  it('leaves room for the "+n" and always keeps one', () => {
    expect(chipsThatFit([40, 40, 40], 110, 4, 20)).toBe(2)
    expect(chipsThatFit([40, 40, 40], 100, 4, 20)).toBe(1)
    expect(chipsThatFit([90, 40], 50, 4, 20)).toBe(1)
  })
})
