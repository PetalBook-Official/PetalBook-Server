// All the tags of a space on one page: to find one, to sort them, and to rename, merge or delete one. The sidebar shows
// only the most used; this is the rest. One request reads every tag with its count and time (GET tags), so searching
// and sorting are done here, and the rows are drawn 200 at a time.

import { useMemo, useState } from 'react'
import { NavLink, useSearchParams } from 'react-router'
import { MoreHorizontal } from 'lucide-react'
import { useActiveSpace, useTags, useUrls } from '@/api/hooks'
import type { TagInfo } from '@/api/types'
import { ErrorState, PageFallback } from '@/components/common'
import { TopBar } from '@/components/layout/TopBar'
import { TagColorMenu, TAG_ATTR, useOpenTagColorMenu } from '@/components/TagColorMenu'
import { tagPillClass, tagPillStyle } from '@/components/TagChip'
import { Button } from '@/components/ui/button'
import { isTagColor, TAG_HUES, parseTagColor } from '@/lib/tagColors'
import { relativeTime } from '@/lib/time'
import { touchHeight, touchMinHeight } from '@/lib/touch'
import { useDocumentTitle } from '@/lib/useDocumentTitle'
import { lang, t } from '@/i18n'

const SORTS = ['count', 'name', 'recent'] as const
type Sort = (typeof SORTS)[number]
const isSort = (v: unknown): v is Sort => SORTS.some((s) => s === v)

// Rows drawn at once.
const CHUNK = 200

const collator = new Intl.Collator(lang)

function sorted(tags: TagInfo[], sort: Sort): TagInfo[] {
  const by: Record<Sort, (a: TagInfo, b: TagInfo) => number> = {
    // The server's own order is by count, then name; keep it whatever the data's order.
    count: (a, b) => b.pages - a.pages || collator.compare(a.tag, b.tag),
    name: (a, b) => collator.compare(a.tag, b.tag),
    recent: (a, b) =>
      (Date.parse(b.updated ?? '') || 0) - (Date.parse(a.updated ?? '') || 0) || collator.compare(a.tag, b.tag),
  }
  return [...tags].sort(by[sort])
}

export default function TagsPage() {
  const urls = useUrls()
  const { id: space, spaces } = useActiveSpace()
  const tags = useTags()
  const [params, setParams] = useSearchParams()
  const asked = params.get('sort')
  const sort: Sort = isSort(asked) ? asked : 'count'
  const [search, setSearch] = useState('')
  const [shown, setShown] = useState(CHUNK)
  useDocumentTitle(`${t.tags.title} · ${spaces.find((s) => s.id === space)?.name ?? space ?? ''} · ${t.appName}`)

  const all = useMemo(() => tags.data?.tags ?? [], [tags.data])
  const needle = search.trim().toLowerCase()
  const rows = useMemo(
    () => sorted(needle ? all.filter((x) => x.tag.toLowerCase().includes(needle)) : all, sort),
    [all, needle, sort],
  )

  let body
  if (tags.isPending) body = <PageFallback />
  else if (tags.isError) body = <ErrorState message={t.tags.loadFailed} onRetry={() => void tags.refetch()} />
  else if (all.length === 0) body = <p className="py-16 text-center text-sm text-muted-foreground">{t.tags.empty}</p>
  else
    body = (
      <>
        <div className="flex flex-col gap-2 @md:flex-row @md:items-center">
          <input
            type="search"
            value={search}
            onChange={(e) => {
              setSearch(e.target.value)
              setShown(CHUNK)
            }}
            placeholder={t.tags.search}
            aria-label={t.tags.search}
            className={`w-full shrink-0 rounded-md border border-input bg-background px-3 text-sm outline-none placeholder:text-muted-foreground focus-visible:border-ring focus-visible:ring-2 focus-visible:ring-ring/40 [&::-webkit-search-cancel-button]:hidden @md:w-auto @md:min-w-0 @md:flex-1 ${touchHeight}`}
          />
          <div
            role="radiogroup"
            aria-label={t.tags.sortLabel}
            className="flex min-w-0 gap-1 rounded-lg bg-muted p-0.5 @md:shrink-0"
          >
            {SORTS.map((s) => (
              <button
                key={s}
                type="button"
                role="radio"
                aria-checked={s === sort}
                onClick={() => setParams(s === 'count' ? {} : { sort: s }, { replace: true })}
                className={`min-w-0 flex-1 rounded-md px-3 text-sm font-medium transition-colors outline-none focus-visible:ring-3 focus-visible:ring-ring/50 ${touchMinHeight} ${s === sort ? 'bg-background shadow-sm' : 'text-muted-foreground hover:text-foreground'}`}
              >
                {t.tags.sort[s]}
              </button>
            ))}
          </div>
        </div>
        <TagColorMenu colorOf={(tag) => all.find((x) => x.tag === tag)?.color}>
          <ul aria-label={t.tags.title} className="divide-y rounded-lg border">
            {rows.slice(0, shown).map((x) => (
              <TagRow key={x.tag} info={x} to={urls.tag(x.tag)} />
            ))}
            {rows.length === 0 && <li className="p-4 text-sm text-muted-foreground">{t.tags.noMatch}</li>}
          </ul>
        </TagColorMenu>
        {rows.length > shown && (
          <div className="flex justify-center">
            <Button variant="outline" className={touchHeight} onClick={() => setShown((n) => n + CHUNK)}>
              {t.tags.showMore(Math.min(CHUNK, rows.length - shown))}
            </Button>
          </div>
        )}
      </>
    )

  return (
    <>
      <TopBar>
        <h1 className="truncate text-sm font-medium">{t.tags.title}</h1>
        {tags.data && <span className="shrink-0 text-xs text-muted-foreground">{t.tags.summary(all.length)}</span>}
      </TopBar>
      <div className="mx-auto w-full max-w-[760px] min-w-0 flex-1 space-y-4 px-4 py-6 @xl:px-5">{body}</div>
    </>
  )
}

// One tag in a line: its colour, its name (which truncates), the time of its newest page, the count at the right edge,
// and the "…" of the menu at 44 px. The line never grows wider than the screen.
function TagRow({ info, to }: { info: TagInfo; to: string }) {
  const openMenu = useOpenTagColorMenu()
  const color = isTagColor(info.color) ? info.color : undefined
  const parsed = parseTagColor(color)
  const swatch = parsed ? (parsed.kind === 'preset' ? TAG_HUES[parsed.name] : parsed.hex) : undefined
  return (
    <li {...{ [TAG_ATTR]: info.tag }} className="flex min-h-11 min-w-0 items-center gap-2 pl-3">
      <span
        role="img"
        aria-label={t.tags.colourSwatch(info.tag)}
        className="size-3 shrink-0 rounded-full ring-1 ring-black/10"
        style={swatch ? { background: swatch } : undefined}
        data-empty={swatch ? undefined : 'true'}
      />
      <div className="flex min-w-0 flex-1 flex-col items-start gap-0.5 py-1.5">
        {/* The pill keeps its size; the link around it is the 44 px target on a touch screen or a tablet. */}
        <NavLink
          to={to}
          className="group flex max-w-full min-w-0 items-center rounded-full outline-none focus-visible:ring-2 focus-visible:ring-ring/50 max-lg:min-h-11 max-lg:min-w-11 pointer-coarse:min-h-11 pointer-coarse:min-w-11"
        >
          <span
            style={tagPillStyle(color)}
            className={tagPillClass(color, 'group-hover:brightness-95 dark:group-hover:brightness-125')}
          >
            <span className="truncate">{info.tag}</span>
          </span>
        </NavLink>
        {info.updated && (
          <span className="max-w-full truncate text-xs text-muted-foreground">
            {t.tags.updated(relativeTime(info.updated))}
          </span>
        )}
      </div>
      <span className="shrink-0 text-right text-sm text-muted-foreground tabular-nums">{t.tags.pages(info.pages)}</span>
      {openMenu ? (
        <button
          type="button"
          aria-label={t.tags.more(info.tag)}
          onClick={(e) => openMenu(e.currentTarget)}
          className="flex size-11 shrink-0 items-center justify-center rounded-md text-muted-foreground outline-none hover:bg-muted hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring/50"
        >
          <MoreHorizontal className="size-4" />
        </button>
      ) : (
        <span className="w-3 shrink-0" />
      )}
    </li>
  )
}
