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

/** How many of the chips fit in `room` pixels when each has the width `widths[i]`, `gap` between them, and "+n" for
 *  the rest takes `more` (and a gap): at least one is always shown, never a "+n" alone. Zero room (a box that was
 *  never measured: a test, a hidden tab) shows them all. */
export function chipsThatFit(widths: readonly number[], room: number, gap: number, more: number): number {
  if (room <= 0 || widths.length === 0) return widths.length
  const upto = (k: number) => widths.slice(0, k).reduce((n, w, i) => n + w + (i > 0 ? gap : 0), 0)
  if (upto(widths.length) <= room) return widths.length
  let k = widths.length - 1
  while (k > 1 && upto(k) + gap + more > room) k--
  return Math.max(k, 1)
}
