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
  // tag): it is cut with an ellipsis there. Undefined when every shown chip has its natural width.
  cap?: number
}

/** What fits of a row's chips on its meta line. `widths` are the chips' natural widths (never a width the layout
 *  squeezed), `line` the width of the whole line, `before` the widths of what comes first on it (the folder, a note),
 *  each followed by `lineGap`; the chips have `gap` between them, and "+n" for the rest takes `more` (and a gap).
 *  At least one chip is always shown, never a "+n" alone; when even that one does not fit it gets a `cap`. A line that
 *  was never laid out (`line` 0: a test, a hidden tab) shows them all, uncapped. */
export function fitChips(
  widths: readonly number[],
  line: number,
  before: readonly number[],
  gap: number,
  lineGap: number,
  more: number,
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
  return k === 1 && widths[0] > left ? { shown: 1, cap: left } : { shown: Math.max(k, 1) }
}
