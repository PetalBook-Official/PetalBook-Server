import { useId } from 'react'
import { ArrowDown, ArrowUp, Pin } from 'lucide-react'
import { useSpacePermissions } from '@/api/hooks'
import type { PageSummary } from '@/api/types'
import type { FileItem } from '@/lib/folders'
import type { SpaceUrls } from '@/lib/urls'
import { t } from '@/i18n'
import { PageCard, PageRow, pageItem, type EntryState } from './Entries'
import { usePinList } from './usePinList'

// A 32 px button that is 44 px on a phone and on a touch screen. It shows when its row is hovered or has the keyboard,
// and always where there is no hover.
const btn =
  'flex size-8 shrink-0 items-center justify-center rounded-md text-muted-foreground outline-none hover:bg-muted hover:text-foreground focus-visible:opacity-100 focus-visible:ring-2 focus-visible:ring-ring/50 disabled:pointer-events-none disabled:opacity-30 max-md:size-11 pointer-coarse:size-11 md:opacity-0 md:group-focus-within/pin:opacity-100 md:group-hover/pin:opacity-100 pointer-coarse:opacity-100'

// The pages a folder shows first, ahead of its listing, in the order the folder's editors gave them. Anyone who can
// write puts them in order: by dragging a row onto another, by Alt+Up and Alt+Down on a row, or by the buttons at its
// end, which are what a touch screen and the keyboard use.
export function PinnedSection({
  folder,
  pinned,
  rev,
  cards,
  urls,
  stateOf,
}: {
  folder: string
  pinned: readonly PageSummary[]
  rev: string
  cards: boolean
  urls: SpaceUrls
  stateOf: (item: FileItem) => EntryState
}) {
  const { write } = useSpacePermissions()
  const list = usePinList(folder, pinned, rev)
  const heading = useId()
  return (
    <section data-slot="pinned-section" aria-labelledby={heading} className="mb-4 border-b border-border/60 pb-3">
      <h2 id={heading} className="mb-1 flex items-center gap-1.5 px-3 text-xs font-medium text-muted-foreground">
        <Pin className="size-3.5" aria-hidden="true" />
        {t.pins.heading}
      </h2>
      <ul
        aria-label={t.pins.section}
        className={
          cards
            ? 'grid grid-cols-1 gap-x-3 @md/main:grid-cols-2 @min-[46rem]/main:grid-cols-3 @min-[62rem]/main:grid-cols-4'
            : 'divide-y divide-border/60'
        }
      >
        {pinned.map((p, i) => {
          const name = p.label || t.list.blankPage
          const controls = write && (
            <div role="group" aria-label={name} className={`flex shrink-0 items-center ${cards ? 'justify-end' : ''}`}>
              <button
                type="button"
                data-pin-action="up"
                aria-label={t.pins.moveUpLabel(name)}
                title={t.pins.moveUp}
                disabled={i === 0 || list.busy}
                onClick={() => list.moveBy(p.id, -1)}
                className={btn}
              >
                <ArrowUp className="size-4" />
              </button>
              <button
                type="button"
                data-pin-action="down"
                aria-label={t.pins.moveDownLabel(name)}
                title={t.pins.moveDown}
                disabled={i === pinned.length - 1 || list.busy}
                onClick={() => list.moveBy(p.id, 1)}
                className={btn}
              >
                <ArrowDown className="size-4" />
              </button>
            </div>
          )
          return (
            <li
              key={p.id}
              data-pin={p.id}
              className={`group/pin min-w-0 ${cards ? 'flex flex-col' : 'flex items-center gap-1'}`}
              {...(write ? { ...list.dragProps(p.id), ...list.keyProps(p.id) } : {})}
            >
              {/* The row or card is its own list item; it sits in a list of its own beside the buttons. */}
              <ul className="min-w-0 flex-1">
                {cards ? (
                  <PageCard page={p} urls={urls} state={stateOf(pageItem(p))} marked={false} />
                ) : (
                  <PageRow
                    page={p}
                    index={i}
                    showFolder={false}
                    urls={urls}
                    state={stateOf(pageItem(p))}
                    marked={false}
                  />
                )}
              </ul>
              {controls}
            </li>
          )
        })}
      </ul>
    </section>
  )
}
