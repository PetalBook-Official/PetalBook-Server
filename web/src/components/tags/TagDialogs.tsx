import { useMemo, useState } from 'react'
import { useLocation, useNavigate } from 'react-router'
import { toast } from 'sonner'
import { ApiError } from '@/api/client'
import { errorMessage, useDeleteTag, useRenameTag, useTagColors, useTags, useUrls, useViews } from '@/api/hooks'
import { TagPill } from '@/components/TagChip'
import { ResponsiveDialog } from '@/components/people/ResponsiveDialog'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { touchHeight } from '@/lib/touch'
import { t } from '@/i18n'

// Renaming, merging and deleting a tag. Each asks for a confirmation that says what will change, with the number of
// pages the person was shown; the server checks that number (`tag_changed`), so a tag that others used meanwhile is
// never changed under a count nobody saw.

export type TagAction = 'rename' | 'merge' | 'delete'

// How many other tags the merge list draws at once.
const PICK_LIMIT = 100

// What a refusal says is the case now: `current` of the answer (the count of the tag, the most one change may rewrite).
function currentOf(e: unknown): { pages?: number; max?: number } {
  if (!(e instanceof ApiError)) return {}
  const c = (e.body as { current?: { pages?: unknown; max?: unknown } } | undefined)?.current
  return {
    pages: typeof c?.pages === 'number' ? c.pages : undefined,
    max: typeof c?.max === 'number' ? c.max : undefined,
  }
}

// Buttons and boxes are 44 px tall on a touch screen and under 1024 px wide.
const touch = touchHeight

type Stage = 'rename' | 'pick' | 'confirm' | 'delete'

export function TagDialog({ tag, action, onClose }: { tag: string; action: TagAction; onClose: () => void }) {
  const urls = useUrls()
  const navigate = useNavigate()
  const { pathname } = useLocation()
  const tags = useTags().data?.tags
  const colors = useTagColors()
  const views = useViews({ tag }).data?.views.length ?? 0
  const rename = useRenameTag()
  const del = useDeleteTag()

  const [stage, setStage] = useState<Stage>(action === 'rename' ? 'rename' : action === 'merge' ? 'pick' : 'delete')
  const [name, setName] = useState(tag)
  const [into, setInto] = useState('')
  const [search, setSearch] = useState('')
  // The count the person is looking at; a `tag_changed` answer replaces it, and asks again.
  const [pages, setPages] = useState(() => tags?.find((x) => x.tag === tag)?.pages ?? 0)
  const [notice, setNotice] = useState('')
  const [error, setError] = useState('')
  const busy = rename.isPending || del.isPending

  // A person looking at the tag's own listing follows it to the new name, or leaves the empty listing.
  const follow = (to: string | null) => {
    const here = (p: string) => {
      try {
        return decodeURIComponent(p)
      } catch {
        return p
      }
    }
    if (here(pathname) === here(urls.tag(tag))) navigate(to === null ? urls.tags() : urls.tag(to), { replace: true })
  }

  const fail = (e: unknown) => {
    const code = e instanceof ApiError ? (e.code as string) : ''
    const cur = currentOf(e)
    if (code === 'tag_changed' && cur.pages !== undefined) {
      setPages(cur.pages)
      setNotice(t.tags.changed(cur.pages))
      setError('')
    } else if (code === 'views_full') setError(t.tags.viewsFull)
    else if (code === 'too_large' && cur.max !== undefined) setError(t.tags.tooLarge(pages, cur.max))
    else if (code === 'not_found') setError(t.tags.gone)
    else toast.error(t.fmt.labelled(t.tags.failed, errorMessage(e, '')))
  }

  const reportSkipped = (n: number) => {
    if (n > 0) toast.warning(t.tags.skipped(n))
  }

  const doRename = (to: string, merge: boolean) => {
    setError('')
    rename.mutate(
      { from: tag, to, pages, merge },
      {
        onSuccess: (r) => {
          toast.success(merge ? t.tags.merged(tag, to, r.pages) : t.tags.renamed(tag, to, r.pages))
          reportSkipped(r.skipped.length)
          follow(to)
          onClose()
        },
        onError: (e) => {
          // A target that exists: the rename becomes the merge into it, with what that does said.
          if (!merge && e instanceof ApiError && e.code === 'exists') {
            setInto(to)
            setNotice('')
            setStage('confirm')
          } else fail(e)
        },
      },
    )
  }

  const doDelete = () => {
    setError('')
    del.mutate(
      { tag, pages },
      {
        onSuccess: (r) => {
          toast.success(t.tags.deleted(tag, r.pages))
          reportSkipped(r.skipped.length)
          follow(null)
          onClose()
        },
        onError: fail,
      },
    )
  }

  const submitName = () => {
    const to = name.trim()
    if (to === '') return setError(t.tags.blankName)
    if (to === tag) return setError(t.tags.sameName)
    doRename(to, false)
  }

  const cancel = (
    <Button type="button" variant="outline" className={touch} onClick={onClose}>
      {t.tags.cancel}
    </Button>
  )
  const message = (
    <>
      {notice && (
        <p role="alert" className="rounded-md border border-amber-500/40 bg-amber-500/10 p-2 text-sm">
          {notice}
        </p>
      )}
      {error && (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      )}
    </>
  )

  if (stage === 'rename')
    return (
      <ResponsiveDialog
        open
        onOpenChange={(o) => !o && !busy && onClose()}
        title={t.tags.renameTitle(tag)}
        footer={
          <>
            {cancel}
            <Button type="submit" form="tag-rename-form" disabled={busy} className={touch}>
              {t.tags.renameConfirm}
            </Button>
          </>
        }
      >
        <form
          id="tag-rename-form"
          className="grid gap-3 py-1"
          onSubmit={(e) => {
            e.preventDefault()
            submitName()
          }}
        >
          <div className="grid gap-1.5">
            <Label htmlFor="tag-rename-name">{t.tags.renameLabel}</Label>
            <Input
              id="tag-rename-name"
              autoFocus
              autoComplete="off"
              spellCheck={false}
              value={name}
              className={touch}
              onFocus={(e) => e.currentTarget.select()}
              onChange={(e) => setName(e.target.value)}
              aria-invalid={error ? true : undefined}
            />
          </div>
          <p className="text-sm text-muted-foreground">{t.tags.renameSummary(pages)}</p>
          {message}
        </form>
      </ResponsiveDialog>
    )

  if (stage === 'pick')
    return (
      <PickDialog
        tag={tag}
        search={search}
        setSearch={setSearch}
        candidates={(tags ?? []).filter((x) => x.tag !== tag)}
        onPick={(to) => {
          setInto(to)
          setStage('confirm')
        }}
        onClose={onClose}
      />
    )

  if (stage === 'confirm') {
    const takes = !colors.has(into) && colors.has(tag)
    return (
      <ResponsiveDialog
        open
        onOpenChange={(o) => !o && !busy && onClose()}
        title={t.tags.mergeConfirmTitle(tag, into)}
        footer={
          <>
            {cancel}
            <Button type="button" disabled={busy} className={touch} onClick={() => doRename(into, true)}>
              {t.tags.mergeConfirm}
            </Button>
          </>
        }
      >
        <div className="grid gap-2 py-1 text-sm">
          <p>{t.tags.mergeSummary(tag, into, pages)}</p>
          <p className="text-muted-foreground">
            {takes ? t.tags.takesColour(into) : t.tags.keepsColour(into)}
            {views > 0 && ` ${t.tags.viewsMove(views)}`}
          </p>
          {message}
        </div>
      </ResponsiveDialog>
    )
  }

  const extras = t.tags.deleteExtras(colors.has(tag), views)
  return (
    <ResponsiveDialog
      open
      onOpenChange={(o) => !o && !busy && onClose()}
      title={t.tags.deleteTitle(tag)}
      footer={
        <>
          {cancel}
          <Button type="button" variant="destructive" disabled={busy} className={touch} onClick={doDelete}>
            {t.tags.deleteConfirm}
          </Button>
        </>
      }
    >
      <div className="grid gap-2 py-1 text-sm">
        <p>
          {t.tags.deleteSummary(tag, pages)}
          {extras && ` ${extras}`}
        </p>
        <p className="text-muted-foreground">{t.tags.deleteKept}</p>
        {message}
      </div>
    </ResponsiveDialog>
  )
}

// The list of the other tags to merge into, with a search box above it.
function PickDialog({
  tag,
  search,
  setSearch,
  candidates,
  onPick,
  onClose,
}: {
  tag: string
  search: string
  setSearch: (v: string) => void
  candidates: { tag: string; pages: number; color?: string }[]
  onPick: (tag: string) => void
  onClose: () => void
}) {
  const colors = useTagColors()
  const needle = search.trim().toLowerCase()
  const shown = useMemo(
    () => (needle ? candidates.filter((x) => x.tag.toLowerCase().includes(needle)) : candidates),
    [candidates, needle],
  )
  return (
    <ResponsiveDialog
      open
      onOpenChange={(o) => !o && onClose()}
      title={t.tags.mergeTitle(tag)}
      footer={
        <Button type="button" variant="outline" className={touch} onClick={onClose}>
          {t.tags.cancel}
        </Button>
      }
    >
      <div className="grid gap-2 py-1">
        {candidates.length === 0 ? (
          <p className="text-sm text-muted-foreground">{t.tags.mergeNone}</p>
        ) : (
          <>
            <Input
              type="search"
              autoFocus
              autoComplete="off"
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              placeholder={t.tags.mergeSearch}
              aria-label={t.tags.mergeSearch}
              className={touch}
            />
            <ul className="grid gap-1" aria-label={t.tags.mergeTitle(tag)}>
              {shown.slice(0, PICK_LIMIT).map((x) => (
                <li key={x.tag} className="min-w-0">
                  <button
                    type="button"
                    onClick={() => onPick(x.tag)}
                    className="flex min-h-11 w-full min-w-0 items-center gap-2 rounded-md px-2 text-left text-sm outline-none hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50"
                  >
                    <TagPill tag={x.tag} color={colors.get(x.tag)} className="min-w-0" />
                    <span className="ml-auto shrink-0 text-xs text-muted-foreground tabular-nums">
                      {t.tags.pages(x.pages)}
                    </span>
                  </button>
                </li>
              ))}
              {shown.length === 0 && <li className="px-2 text-sm text-muted-foreground">{t.tags.mergeNoMatch}</li>}
            </ul>
          </>
        )}
      </div>
    </ResponsiveDialog>
  )
}
