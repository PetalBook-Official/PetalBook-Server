import { describe, expect, it } from 'vitest'
import type { PageSummary } from '@/api/types'
import { t } from '@/i18n'
import { fitChips, narrowRow, rowFit, type RowMetrics } from './narrowRow'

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
  it('shows only the "+n" when there is no room even for a capped chip, never an empty pill', () => {
    // 30 of room, a "+n" of 20 and a gap: 6 left for the first chip, less than the 24 a capped chip needs.
    expect(fitChips([100, 40], 30, [], 4, 8, 20, 24)).toEqual({ shown: 0 })
    // One chip alone in less than the narrowest cap: "+1".
    expect(fitChips([100], 20, [], 4, 8, 20, 24)).toEqual({ shown: 0 })
    // No room at all after the folder.
    expect(fitChips([40], 60, [60], 4, 8, 20, 24)).toEqual({ shown: 0 })
    // Room for a cap of 24 or more is a capped chip.
    expect(fitChips([100], 30, [], 4, 8, 20, 24)).toEqual({ shown: 1, cap: 30 })
  })
})

describe('rowFit', () => {
  // Every character 6px in any font; a tag without a colour adds 18 (padding and border), a coloured one 16, a source
  // 18; the folder's icon and gap 16; "+" 7 and each digit 7.
  const metrics: RowMetrics = {
    line: 200,
    star: 24,
    gap: 4,
    lineGap: 8,
    tag: 18,
    colored: 16,
    source: 18,
    folder: 16,
    plus: 7,
    digit: 7,
    minCap: 30,
    tagFont: 'tag',
    sourceFont: 'source',
    folderFont: 'folder',
  }
  const measure = (text: string) => [...text].length * 6
  const none = () => false
  const row = (tags: string[], over: Partial<PageSummary> = {}) =>
    narrowRow({ kind: 'page', page: page({ tags, folder: '', ...over }) }, true)

  it('adds what each kind of chip adds to its text, and the folder before them', () => {
    // Chips of 18+12=30 each with gaps of 4: six take 200; with "+n" (7+7) room is left for five (5*30+4*4+4+14=184).
    expect(rowFit(row(['ab', 'cd', 'ef', 'gh', 'ij', 'kl']), metrics, none, false, measure)).toEqual({ shown: 6 })
    expect(rowFit(row(['ab', 'cd', 'ef', 'gh', 'ij', 'kl', 'mn']), metrics, none, false, measure)).toEqual({
      shown: 5,
    })
    // Coloured tags are 2px narrower: in 196 six of 30 (200) do not fit, six of 28 (188) do.
    const six = row(['ab', 'cd', 'ef', 'gh', 'ij', 'kl'])
    expect(rowFit(six, { ...metrics, line: 196 }, none, false, measure)).toEqual({ shown: 5 })
    expect(rowFit(six, { ...metrics, line: 196 }, () => true, false, measure)).toEqual({ shown: 6 })
    // A folder of 16+36 and a gap of 8 leave 140: four chips of 30 with gaps take 132, five with "+n" do not fit.
    expect(rowFit(row(['ab', 'cd', 'ef', 'gh'], { folder: 'Folder' }), metrics, none, false, measure)).toEqual({
      shown: 4,
    })
  })

  it("gives a favourite's row less room by the width of its star", () => {
    const tags = ['ab', 'cd', 'ef', 'gh', 'ij', 'kl']
    expect(rowFit(row(tags), metrics, none, false, measure).shown).toBe(6)
    // 176 left: five with "+1" would take 184, four with "+2" take 150.
    expect(rowFit(row(tags), metrics, none, true, measure).shown).toBe(4)
  })

  it('holds the folder to 45% of the line', () => {
    // A folder name of 60 characters would be 376 wide: held to 90, it leaves 102 for the chips (three of 30 = 98).
    const m = row(['ab', 'cd', 'ef'], { folder: 'x'.repeat(60) })
    expect(rowFit(m, metrics, none, false, measure)).toEqual({ shown: 3 })
  })

  it('caps a lone long tag, and shows only "+n" when there is not room for a capped one', () => {
    expect(rowFit(row(['x'.repeat(50)]), metrics, none, false, measure)).toEqual({ shown: 1, cap: 200 })
    expect(rowFit(row(['x'.repeat(50)]), { ...metrics, line: 20 }, none, false, measure)).toEqual({ shown: 0 })
  })

  it('shows everything when nothing can be measured or the line was not laid out', () => {
    const m = row(['ab', 'cd', 'ef', 'gh', 'ij', 'kl', 'mn'])
    expect(rowFit(m, metrics, none, false, () => null)).toEqual({ shown: 7 })
    expect(rowFit(m, { ...metrics, line: 0 }, none, false, measure)).toEqual({ shown: 7 })
    expect(rowFit(m, null, none, false, measure)).toEqual({ shown: 7 })
  })

  it('counts the sources among the chips, at their own width', () => {
    const m = row(['ab'], { source: ['电影院'] })
    expect(m.chips.map((c) => c.kind)).toEqual(['tag', 'source'])
    expect(rowFit(m, { ...metrics, line: 70 }, none, false, measure)).toEqual({ shown: 2 })
    expect(rowFit(m, { ...metrics, line: 60 }, none, false, measure)).toEqual({ shown: 1 })
  })
})
