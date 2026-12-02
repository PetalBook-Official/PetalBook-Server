// The rows of a list on a narrow screen (a phone, or a column too narrow for a table): one anatomy for a page and a
// folder in whatever list they are (a folder's, Recent, a tag, a search), set out by lib/narrowRow.
//
//   [icon]  Title                                        date   [★] [⋯]
//           Subtitle (when the page has one)
//           folder · tag tag +2
//
// The whole row opens it. The "⋯" button, and a long press, open the menu that holds every action, favourite among
// them; the star before the button is only there for a page or folder that is a favourite, so that the state shows
// without a second button on every row. While something is selected the icon is a checkbox and a tap on the row
// selects. Rows are separated by hairlines, 56px at least, and every control is 44px.

import { useLayoutEffect, useRef, useState } from 'react'
import { Link } from 'react-router'
import { FileText, Folder as FolderIcon, Star } from 'lucide-react'
import { useCanFavorite, useFavorite, useSpacePermissions, useUrls } from '@/api/hooks'
import { PageIcon } from '@/components/icons/PageIcon'
import { TagChip } from '@/components/TagChip'
import { useFolderStyle, usePageStyle } from '@/lib/icons/useStyles'
import { fitChips, narrowRow, type ChipFit, type NarrowChip, type NarrowRowModel } from '@/lib/narrowRow'
import { rowKey, type TableRow } from '@/lib/folderTable'
import { observeSize } from '@/lib/sizeObserver'
import { absoluteTime, relativeTime } from '@/lib/time'
import { t } from '@/i18n'
import { useDropTarget } from './useDropTarget'
import { ENTRY_ATTR, MoreButton } from './FileContextMenu'
import { useFileOps } from './FileOps'
import { folderItem, pageItem, useDragSource, useEntryClick, type EntryState } from './Entries'

// The gaps of the meta line (gap-2) and between its chips (gap-1), in pixels.
const LINE_GAP = 8
const GAP = 4

function Chip({ chip, cap, measuring }: { chip: NarrowChip; cap?: number; measuring?: boolean }) {
  // A chip never shrinks: it has its natural width, or, the one very long chip shown alone, the width it is capped to,
  // cut with an ellipsis. The copies that are measured have no limit at all.
  const width = measuring ? 'max-w-none' : 'max-w-full'
  const style = cap !== undefined ? { maxWidth: cap } : undefined
  return chip.kind === 'tag' ? (
    <TagChip tag={chip.text} className={`shrink-0 ${width}`} style={style} />
  ) : (
    <span
      data-slot={measuring ? undefined : 'source-chip'}
      title={chip.text}
      style={style}
      className={`inline-block min-w-0 shrink-0 truncate rounded-full border px-2 py-0.5 text-xs leading-tight ${width}`}
    >
      {chip.text}
    </span>
  )
}

// The small line under a page's title: its folder (where the list spans folders) and its tags and sources, as many as
// fit with "+n" for the rest, on one line that never wraps or runs over.
//
// What fits is worked out from the chips' natural widths, read from copies of every chip drawn invisibly and out of the
// flow (they cannot be squeezed), and from the width of the line and of the folder, neither of which depends on the
// chips: what a measure decides never changes what it measures, so it cannot loop. It is measured in a layout effect,
// before the row is painted, and again when the line changes width, the chips change, or the fonts finish loading.
function MetaLine({ m }: { m: NarrowRowModel }) {
  const line = useRef<HTMLSpanElement>(null)
  const folder = useRef<HTMLSpanElement>(null)
  const probe = useRef<HTMLSpanElement>(null)
  const [fit, setFit] = useState<ChipFit>({ shown: m.chips.length })
  const key = m.chips.map((c) => `${c.kind}:${c.text}`).join('\n')
  useLayoutEffect(() => {
    const el = line.current
    const copies = probe.current
    if (!el || !copies) return
    const measure = () => {
      const width = (e: Element | null) => (e ? e.getBoundingClientRect().width : 0)
      // The chips themselves (the children before the "+n"), each at its natural width.
      const widths = Array.from(copies.children)
        .filter((c) => !c.hasAttribute('data-more'))
        .map(width)
      const before = [folder.current].filter((e) => e !== null).map(width)
      const next = fitChips(widths, width(el), before, GAP, LINE_GAP, width(copies.querySelector('[data-more]')))
      setFit((prev) => (prev.shown === next.shown && prev.cap === next.cap ? prev : next))
    }
    measure()
    let live = true
    // Not every engine has document.fonts (jsdom has not).
    void document.fonts?.ready.then(() => live && measure())
    // One observer for every row of every list (lib/sizeObserver): a list of hundreds of rows makes one, not hundreds.
    const stopLine = observeSize(el, measure)
    const stopCopies = observeSize(copies, measure)
    return () => {
      live = false
      stopLine()
      stopCopies()
    }
  }, [key])
  const k = Math.min(fit.shown, m.chips.length)
  const rest = m.chips.length - k
  return (
    <span
      ref={line}
      data-slot="row-meta"
      className="mt-1 flex min-w-0 items-center gap-2 text-xs text-muted-foreground"
    >
      {m.note && <span className="truncate">{m.note}</span>}
      {m.folder && (
        <span
          ref={folder}
          data-slot="row-folder"
          className="inline-flex max-w-[45%] min-w-0 shrink-0 items-center gap-1"
          title={m.folder}
        >
          <FolderIcon className="size-3 shrink-0" aria-hidden="true" />
          <span className="truncate">{m.folder}</span>
        </span>
      )}
      {m.chips.length > 0 && (
        <span data-slot="row-chips" className="relative flex min-w-0 flex-1 flex-nowrap items-center overflow-hidden">
          {/* What is seen: the chips that fit and "+n". A screen reader hears the whole list instead (below). */}
          <span aria-hidden="true" data-slot="row-chips-shown" className="flex min-w-0 items-center gap-1">
            {m.chips.slice(0, k).map((c, i) => (
              <Chip key={`${c.kind}:${c.text}`} chip={c} cap={i === 0 ? fit.cap : undefined} />
            ))}
            {rest > 0 && (
              <span data-slot="row-more" className="shrink-0 text-xs text-muted-foreground tabular-nums">
                +{rest}
              </span>
            )}
          </span>
          <span data-slot="row-chips-text" className="sr-only">
            {t.list.rowChips(
              t.fmt.list(m.chips.filter((c) => c.kind === 'tag').map((c) => c.text)),
              t.fmt.list(m.chips.filter((c) => c.kind === 'source').map((c) => c.text)),
            )}
          </span>
          {/* The copies that are measured: every chip at its natural width, and the widest "+n" there can be. */}
          <span
            ref={probe}
            aria-hidden="true"
            data-slot="chip-measure"
            className="pointer-events-none invisible absolute top-0 left-0 flex w-max gap-1"
          >
            {m.chips.map((c) => (
              <Chip key={`${c.kind}:${c.text}`} chip={c} measuring />
            ))}
            <span data-more className="text-xs tabular-nums">
              +{m.chips.length}
            </span>
          </span>
        </span>
      )}
    </span>
  )
}

// A favourite's mark: the state, not a button (the menu toggles it). Only for someone who can have favourites: not in a
// view as someone, nor in a space they are not a member of, where the list is never asked for.
function FavouriteMark({ row }: { row: TableRow }) {
  const allowed = useCanFavorite()
  const on =
    useFavorite(
      !allowed
        ? null
        : row.kind === 'page'
          ? { kind: 'page', target: row.page.id }
          : { kind: 'folder', target: row.folder.path },
    ) !== undefined
  if (!on) return null
  return (
    <span
      data-slot="favourite-mark"
      role="img"
      aria-label={t.fav.add}
      className="flex size-6 shrink-0 items-center justify-center self-center"
    >
      <Star className="size-4 fill-amber-400 text-amber-500" aria-hidden="true" />
    </span>
  )
}

function NarrowRow({ row, spansFolders, state }: { row: TableRow; spansFolders: boolean; state: EntryState }) {
  const m: NarrowRowModel = narrowRow(row, spansFolders)
  const urls = useUrls()
  const ops = useFileOps()
  const { write } = useSpacePermissions()
  const pick = useEntryClick(state)
  const item = row.kind === 'page' ? pageItem(row.page) : folderItem(row.folder)
  const drag = useDragSource({ ...state, dragItems: () => (state.selected ? state.dragItems() : [item]) })
  const drop = useDropTarget(
    row.kind === 'folder' ? row.folder.path : '\u0000',
    ops?.index,
    (items, target) => void ops?.moveTo(items, target),
  )
  const pageStyle = usePageStyle()
  const folderStyle = useFolderStyle()
  const style = row.kind === 'page' ? pageStyle(row.page) : folderStyle(row.folder.path)
  const to = row.kind === 'page' ? urls.page(row.page.id) : urls.folder(row.folder.path)
  const selecting = write && state.selecting
  const over = row.kind === 'folder' && drop.over
  return (
    <li
      {...{ [ENTRY_ATTR]: rowKey(row) }}
      data-slot="narrow-row"
      data-kind={m.kind}
      {...(row.kind === 'folder' ? drop.props : {})}
      className={`group/entry relative flex min-h-14 items-stretch transition-colors ${over ? 'bg-primary/15 ring-2 ring-primary/40 ring-inset' : state.selected ? 'bg-primary/10' : ''} ${drag.dragging ? 'opacity-50' : ''}`}
    >
      <Link
        to={to}
        {...drag.props}
        onClick={(e) => {
          // The click rule of every list's rows (useEntryClick): ctrl/⌘-click selects, as on a wide row; a new tab is
          // the middle click's or the menu's "Open in new tab".
          if (selecting && !(e.shiftKey || e.metaKey || e.ctrlKey)) {
            // A tap while something is selected picks the row instead of opening it.
            e.preventDefault()
            state.pick({ shift: false })
            return
          }
          pick(e)
        }}
        className="flex min-w-0 flex-1 items-start gap-3 py-2.5 pr-2 pl-3 outline-none focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:ring-inset"
      >
        <span
          className={`mt-0.5 flex size-6 shrink-0 items-center justify-center text-muted-foreground ${selecting ? 'invisible' : ''}`}
        >
          <PageIcon
            icon={style.icon}
            color={style.color}
            fallback={
              row.kind === 'page' ? (
                <FileText className="size-[18px]" />
              ) : (
                <FolderIcon className="size-[18px] fill-current/15" />
              )
            }
            className="size-[18px]"
          />
        </span>
        <span className="min-w-0 flex-1">
          <span className="flex items-baseline gap-2">
            <span
              className={`min-w-0 flex-1 truncate text-[0.95rem] ${m.untitled ? 'text-muted-foreground' : 'font-medium'}`}
            >
              {m.title}
            </span>
            {m.date && (
              <time
                dateTime={m.date}
                title={m.date.length > 10 ? absoluteTime(m.date) : m.date}
                className="shrink-0 text-xs whitespace-nowrap text-muted-foreground tabular-nums"
              >
                {m.date.length > 10 ? relativeTime(m.date) : m.date}
              </time>
            )}
          </span>
          {m.subtitle && <span className="block truncate text-sm text-muted-foreground">{m.subtitle}</span>}
          {(m.folder || m.note || m.chips.length > 0) && <MetaLine m={m} />}
        </span>
      </Link>
      <FavouriteMark row={row} />
      <MoreButton label={m.title} className="size-11 shrink-0 self-center opacity-100" />
      {selecting && (
        <button
          type="button"
          role="checkbox"
          data-slot="row-check"
          aria-checked={state.selected}
          aria-label={t.manage.selectItem(m.title)}
          onClick={(e) => {
            e.preventDefault()
            e.stopPropagation()
            state.pick({ shift: e.shiftKey })
          }}
          className="absolute inset-y-0 left-0 flex w-12 items-center justify-center outline-none focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:ring-inset"
        >
          <span
            className={`flex size-5 items-center justify-center rounded border ${state.selected ? 'border-primary bg-primary text-primary-foreground' : 'border-input bg-background'}`}
          >
            {state.selected && (
              <svg
                viewBox="0 0 16 16"
                className="size-3.5"
                fill="none"
                stroke="currentColor"
                strokeWidth="3"
                aria-hidden="true"
              >
                <path d="M3 8.5l3.2 3L13 4.5" />
              </svg>
            )}
          </span>
        </button>
      )}
    </li>
  )
}

/** The `<ul>` of narrow rows. `spansFolders` is whether the list holds pages of several folders (it then names each
 *  page's folder). */
export function NarrowList({
  rows,
  spansFolders,
  stateOf,
}: {
  rows: TableRow[]
  spansFolders: boolean
  stateOf: (row: TableRow) => EntryState
}) {
  return (
    <ul className="divide-y divide-border/60" data-slot="phone-rows">
      {rows.map((r) => (
        <NarrowRow key={rowKey(r)} row={r} spansFolders={spansFolders} state={stateOf(r)} />
      ))}
    </ul>
  )
}
