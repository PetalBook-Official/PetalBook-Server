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
import { useFavorite, useSpacePermissions, useUrls } from '@/api/hooks'
import { PageIcon } from '@/components/icons/PageIcon'
import { TagChip } from '@/components/TagChip'
import { useFolderStyle, usePageStyle } from '@/lib/icons/useStyles'
import { chipsThatFit, narrowRow, type NarrowChip, type NarrowRowModel } from '@/lib/narrowRow'
import { rowKey, type TableRow } from '@/lib/folderTable'
import { absoluteTime, relativeTime } from '@/lib/time'
import { t } from '@/i18n'
import { useDropTarget } from './useDropTarget'
import { ENTRY_ATTR, MoreButton } from './FileContextMenu'
import { useFileOps } from './FileOps'
import { folderItem, pageItem, useDragSource, useEntryClick, type EntryState } from './Entries'

const GAP = 4

function Chip({ chip }: { chip: NarrowChip }) {
  return chip.kind === 'tag' ? (
    <TagChip tag={chip.text} className="shrink-0" />
  ) : (
    <span
      data-slot="source-chip"
      title={chip.text}
      className="inline-block max-w-full min-w-0 shrink-0 truncate rounded-full border px-2 py-0.5 text-xs leading-tight"
    >
      {chip.text}
    </span>
  )
}

// The tags and sources of a row in one line: as many as fit, and "+n" for the rest. Every chip is drawn (those that do
// not fit are out of the flow and invisible) so that its width can be read, and what fits is worked out again whenever
// the line changes width.
function FitChips({ chips }: { chips: NarrowChip[] }) {
  const box = useRef<HTMLSpanElement>(null)
  const [shown, setShown] = useState(chips.length)
  const key = chips.map((c) => `${c.kind}:${c.text}`).join('\n')
  useLayoutEffect(() => {
    const el = box.current
    if (!el) return
    const measure = () => {
      const widths = Array.from(el.querySelectorAll<HTMLElement>('[data-chip]')).map((c) => c.offsetWidth)
      const more = el.querySelector<HTMLElement>('[data-more-probe]')?.offsetWidth ?? 0
      setShown(chipsThatFit(widths, el.clientWidth, GAP, more))
    }
    measure()
    if (typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(measure)
    ro.observe(el)
    return () => ro.disconnect()
  }, [key])
  const k = Math.min(shown, chips.length)
  const rest = chips.length - k
  const out = 'pointer-events-none invisible absolute'
  return (
    <span
      ref={box}
      data-slot="row-chips"
      className="relative flex min-w-0 flex-1 flex-nowrap items-center gap-1 overflow-hidden"
    >
      {chips.map((c, i) => (
        <span
          key={`${c.kind}:${c.text}`}
          data-chip
          className={`inline-flex min-w-0 ${i < k ? '' : out}`}
          aria-hidden={i < k ? undefined : true}
        >
          <Chip chip={c} />
        </span>
      ))}
      {rest > 0 && (
        <span data-slot="row-more" className="shrink-0 text-xs text-muted-foreground tabular-nums">
          +{rest}
        </span>
      )}
      {/* Wide enough for the longest "+n" there can be, to leave room for it. */}
      <span data-more-probe aria-hidden="true" className={`${out} text-xs tabular-nums`}>
        +{chips.length}
      </span>
    </span>
  )
}

// A favourite's mark: the state, not a button (the menu toggles it).
function FavouriteMark({ row }: { row: TableRow }) {
  const on =
    useFavorite(
      row.kind === 'page' ? { kind: 'page', target: row.page.id } : { kind: 'folder', target: row.folder.path },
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
          {(m.folder || m.note || m.chips.length > 0) && (
            <span className="mt-1 flex min-w-0 items-center gap-2 text-xs text-muted-foreground">
              {m.note && <span className="truncate">{m.note}</span>}
              {m.folder && (
                <span
                  data-slot="row-folder"
                  className="inline-flex max-w-[45%] min-w-0 shrink-0 items-center gap-1"
                  title={m.folder}
                >
                  <FolderIcon className="size-3 shrink-0" aria-hidden="true" />
                  <span className="truncate">{m.folder}</span>
                </span>
              )}
              {m.chips.length > 0 && <FitChips chips={m.chips} />}
            </span>
          )}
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
