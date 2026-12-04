// What a row of a list says on a narrow screen: the one anatomy of a page (and a folder) in a list, whichever list it is
// in. Pure, so that the rules (which line there is, where the folder name shows) are tested without a page.
//
//   icon | title (one line)                         date
//        | subtitle (only when the page has one)
//        | folder (only where the list spans folders) · tags and sources, cut to what fits with a "+n"
//
// and at the end of the row a star when it is a favourite, then the "…" menu that holds every action.

import type { PageSummary } from '@/api/types'
import { t } from '@/i18n'
import type { TableRow } from '@/lib/folderTable'

export interface NarrowChip {
  kind: 'tag' | 'source'
  text: string
}

export interface NarrowRowModel {
  key: string
  kind: 'page' | 'folder'
  title: string
  // An untitled page shows its first line, in a lighter colour.
  untitled: boolean
  // When it was changed (ISO), if known.
  date?: string
  subtitle?: string
  // The folder a page is in: only in a list that spans folders (recent, a tag, a search), never inside a folder.
  folder?: string
  // A folder's own line: how many pages it holds.
  note?: string
  // The page is pinned in its folder.
  pinned?: boolean
  chips: NarrowChip[]
}

export function narrowRow(row: TableRow, spansFolders: boolean): NarrowRowModel {
  if (row.kind === 'folder') {
    return {
      key: `f:${row.folder.path}`,
      kind: 'folder',
      title: row.folder.name,
      untitled: false,
      date: row.folder.updated || undefined,
      note: t.ftable.pages(row.folder.total),
      chips: [],
    }
  }
  const p: PageSummary = row.page
  return {
    key: `p:${p.id}`,
    kind: 'page',
    title: p.label || t.list.blankPage,
    untitled: !!p.untitled,
    date: p.updated,
    subtitle: p.subtitle || undefined,
    folder: spansFolders && p.folder ? p.folder : undefined,
    ...(p.pinned ? { pinned: true } : {}),
    chips: [
      ...(p.tags ?? []).map((text): NarrowChip => ({ kind: 'tag', text })),
      ...p.source.map((text): NarrowChip => ({ kind: 'source', text })),
    ],
  }
}

export interface ChipFit {
  // How many chips are shown, from the first: the rest are counted in a "+n".
  shown: number
  // The width the first chip is held to when it is shown alone and is wider than the room left for it (a very long
  // tag): it is cut with an ellipsis there. Undefined when every shown chip has its natural width. `shown` is 0 when
  // even a capped chip has no room: the row then shows only the "+n".
  cap?: number
}

/** What fits of a row's chips on its meta line. `widths` are the chips' natural widths (never a width the layout
 *  squeezed), `line` the width of the whole line, `before` the widths of what comes first on it (the folder, a note),
 *  each followed by `lineGap`; the chips have `gap` between them, and "+n" for the rest takes `more` (and a gap).
 *  When even the first chip does not fit it gets a `cap`, cut with an ellipsis; when that cap would be narrower than
 *  `minCap` (no room for a letter and the ellipsis) no chip is shown, only the "+n" of them all: never an empty pill.
 *  A line that was never laid out (`line` 0: a test, a hidden tab) shows them all, uncapped. */
export function fitChips(
  widths: readonly number[],
  line: number,
  before: readonly number[],
  gap: number,
  lineGap: number,
  more: number,
  minCap = 0,
): ChipFit {
  const n = widths.length
  if (line <= 0 || n === 0) return { shown: n }
  const room = line - before.reduce((s, w) => s + w + lineGap, 0)
  const upto = (k: number) => widths.slice(0, k).reduce((s, w, i) => s + w + (i > 0 ? gap : 0), 0)
  if (upto(n) <= room) return { shown: n }
  let k = Math.max(n - 1, 1)
  while (k > 1 && upto(k) + gap + more > room) k--
  // k is 1 here when nothing more fits: the first chip alone, with the "+n" when there are more.
  const left = Math.max(0, n > 1 ? room - gap - more : room)
  if (k === 1 && widths[0] > left) return left < minCap ? { shown: 0 } : { shown: 1, cap: left }
  return { shown: Math.max(k, 1) }
}

/** What the rows of one list have in common, read once for the whole list (NarrowList's probe row), never per row:
 *  the room a row's meta line has, and what each part of it adds to the width of its text. */
export interface RowMetrics {
  // The width of the meta line of a row that is not a favourite; a favourite's is shorter by `star`, its mark.
  line: number
  star: number
  // Between two chips, and between the folder and the chips.
  gap: number
  lineGap: number
  // What a chip adds to its text (padding and border): a tag without a colour, a coloured tag, a source.
  tag: number
  colored: number
  source: number
  // What the folder adds to its name (its icon and the gap after it). It is held to 45% of the line.
  folder: number
  // "+n" in tabular digits: its "+" and each digit.
  plus: number
  digit: number
  // The narrowest a capped chip is worth drawing: its padding, a letter and the ellipsis.
  minCap: number
  // The fonts of a tag, a source and the folder's name.
  tagFont: string
  sourceFont: string
  folderFont: string
}

export const FOLDER_SHARE = 0.45

/** How many of a row's chips show, worked out from cached text widths and the list's metrics alone: no layout is read.
 *  `colored` says whether a tag has a colour (its chip has no border), `favourite` whether the row has the star. Without
 *  a measure (`measure` answers null: jsdom) or a laid-out line, every chip shows. */
export function rowFit(
  m: NarrowRowModel,
  metrics: RowMetrics | null,
  colored: (tag: string) => boolean,
  favourite: boolean,
  measure: (text: string, font: string) => number | null,
): ChipFit {
  const n = m.chips.length
  if (n === 0 || !metrics || metrics.line <= 0) return { shown: n }
  const line = metrics.line - (favourite ? metrics.star : 0)
  const widths: number[] = []
  for (const c of m.chips) {
    const w = measure(c.text, c.kind === 'tag' ? metrics.tagFont : metrics.sourceFont)
    if (w === null) return { shown: n }
    widths.push(w + (c.kind === 'source' ? metrics.source : colored(c.text) ? metrics.colored : metrics.tag))
  }
  const before: number[] = []
  if (m.folder) {
    const w = measure(m.folder, metrics.folderFont)
    if (w === null) return { shown: n }
    before.push(Math.min(w + metrics.folder, line * FOLDER_SHARE))
  }
  const more = metrics.plus + String(n).length * metrics.digit
  return fitChips(widths, line, before, metrics.gap, metrics.lineGap, more, metrics.minCap)
}
