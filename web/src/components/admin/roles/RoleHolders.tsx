import { useState } from 'react'
import { Plus, Trash2 } from 'lucide-react'
import { toast } from 'sonner'
import { useOrgMembersPage, useAdminGroups } from '@/api/admin'
import { useGrantRole, useRevokeRole, useRoleDetail } from '@/api/roles'
import type { CustomRole, RoleHolder } from '@/api/types'
import { FormMessage } from '@/components/auth/Field'
import { ErrorState, PageFallback, Spinner } from '@/components/common'
import { ResponsiveDialog } from '@/components/people/ResponsiveDialog'
import { RowMenu } from '@/components/people/RowMenu'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { useDebounced } from '@/lib/useDebounced'
import { t } from '@/i18n'
import { tr } from '@/i18n/roles'
import { roleError } from './useRolesAccess'

// Who holds an organisation role directly: people and groups, with a way to give it to more of them (a search of the
// organisation's members and groups) and to take it back. (A role held through a group is the group's; everyone in the
// group holds it too.)
export function RoleHolders({ tenant, role, canManage }: { tenant: string; role: CustomRole; canManage: boolean }) {
  const detail = useRoleDetail(tenant, role.id)
  const revoke = useRevokeRole(tenant)
  const [error, setError] = useState('')
  const [adding, setAdding] = useState<'user' | 'group' | null>(null)
  const take = async (h: RoleHolder) => {
    setError('')
    try {
      await revoke.mutateAsync({ id: role.id, kind: h.kind, subject: h.id })
      toast.success(tr.holders.removed(h.name))
    } catch (e) {
      setError(roleError(e))
    }
  }
  const holders = detail.data?.holders
  return (
    <section
      className="grid min-w-0 grid-cols-1 gap-4"
      aria-labelledby={`role-holders-${role.id}`}
      data-slot="role-holders-section"
    >
      <div className="grid grid-cols-1 gap-0.5">
        <h4 id={`role-holders-${role.id}`} className="text-sm font-semibold">
          {tr.holders.title}
        </h4>
        <p className="text-xs text-muted-foreground">{tr.holders.help}</p>
      </div>
      <FormMessage>{error}</FormMessage>
      {detail.isPending ? (
        <PageFallback />
      ) : detail.isError ? (
        <ErrorState
          message={t.fmt.labelled(tr.holders.loadFailed, detail.error.message)}
          onRetry={() => void detail.refetch()}
        />
      ) : (
        <>
          <HolderList
            kind="user"
            title={tr.holders.people}
            empty={tr.holders.noPeople}
            items={holders?.people ?? []}
            total={detail.data?.role.people ?? role.people}
            canManage={canManage}
            busy={revoke.isPending}
            onAdd={() => setAdding('user')}
            onTake={take}
          />
          <HolderList
            kind="group"
            title={tr.holders.groups}
            empty={tr.holders.noGroups}
            items={holders?.groups ?? []}
            total={detail.data?.role.groups ?? role.groups}
            canManage={canManage}
            busy={revoke.isPending}
            onAdd={() => setAdding('group')}
            onTake={take}
          />
        </>
      )}
      {adding && (
        <HolderPicker
          tenant={tenant}
          role={role}
          kind={adding}
          taken={new Set((adding === 'user' ? holders?.people : holders?.groups)?.map((h) => h.id))}
          onClose={() => setAdding(null)}
        />
      )}
    </section>
  )
}

function HolderList({
  kind,
  title,
  empty,
  items,
  total,
  canManage,
  busy,
  onAdd,
  onTake,
}: {
  kind: 'user' | 'group'
  title: string
  empty: string
  items: RoleHolder[]
  total: number
  canManage: boolean
  busy: boolean
  onAdd: () => void
  onTake: (h: RoleHolder) => Promise<void>
}) {
  return (
    <div className="grid min-w-0 grid-cols-1 gap-2" data-holders={kind}>
      <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
        <h5 className="text-xs font-medium text-muted-foreground">
          {title} <span className="tabular-nums">({total})</span>
        </h5>
        {canManage && (
          <Button type="button" variant="outline" className="h-10" onClick={onAdd}>
            <Plus aria-hidden="true" />
            {tr.holders.add}
          </Button>
        )}
      </div>
      {items.length === 0 ? (
        <p className="text-sm text-muted-foreground">{empty}</p>
      ) : (
        <ul className="divide-y rounded-lg border">
          {items.map((h) => (
            <li
              key={h.id}
              data-holder={h.id}
              className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 px-3 py-1.5"
            >
              <div className="min-w-0 flex-1 basis-40">
                <div className="truncate text-sm font-medium" title={h.name}>
                  {h.name}
                </div>
                {h.username && <div className="truncate text-xs text-muted-foreground">{h.username}</div>}
              </div>
              {canManage && (
                <RowMenu
                  label={t.fmt.labelled(tr.holders.remove, h.name)}
                  actions={[
                    {
                      label: tr.holders.remove,
                      icon: <Trash2 />,
                      destructive: true,
                      disabled: busy,
                      onSelect: () => void onTake(h),
                    },
                  ]}
                />
              )}
            </li>
          ))}
        </ul>
      )}
      {total > items.length && <p className="text-xs text-muted-foreground">{tr.holders.shown(items.length)}</p>}
    </div>
  )
}

interface Candidate {
  id: string
  label: string
  sub?: string
  suspended?: boolean
}

// Finding members or groups of the organisation by name, ticking several, and giving them the role. Those who hold it
// already are listed, ticked and not to be chosen again.
function HolderPicker({
  tenant,
  role,
  kind,
  taken,
  onClose,
}: {
  tenant: string
  role: CustomRole
  kind: 'user' | 'group'
  taken: ReadonlySet<string>
  onClose: () => void
}) {
  const grant = useGrantRole(tenant)
  const [text, setText] = useState('')
  const q = useDebounced(text.trim(), 250)
  const [picked, setPicked] = useState<Map<string, Candidate>>(new Map())
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const members = useOrgMembersPage(tenant, { q: q || undefined, sort: 'name', limit: 20 }, kind === 'user' && q !== '')
  const groups = useAdminGroups(q, '', kind === 'group' && q !== '')
  const items: Candidate[] =
    q === ''
      ? []
      : kind === 'user'
        ? (members.data?.members ?? []).map((m) => ({
            id: m.userId,
            label: m.name,
            sub: m.username,
            suspended: m.state === 'suspended',
          }))
        : (groups.data?.pages.flatMap((p) => p.items) ?? []).slice(0, 20).map((g) => ({ id: g.id, label: g.name }))
  const searching = q !== '' && (kind === 'user' ? members.isFetching : groups.isFetching) && items.length === 0
  const failed = q !== '' && (kind === 'user' ? members.isError : groups.isError)
  const toggle = (c: Candidate) =>
    setPicked((prev) => {
      const next = new Map(prev)
      if (next.has(c.id)) next.delete(c.id)
      else next.set(c.id, c)
      return next
    })
  const add = async () => {
    if (busy || picked.size === 0) return
    setBusy(true)
    setError('')
    let done = 0
    try {
      for (const c of picked.values()) {
        await grant.mutateAsync({ id: role.id, kind, subject: c.id })
        done++
      }
      toast.success(tr.holders.added(done))
      onClose()
    } catch (e) {
      setError(roleError(e))
      setBusy(false)
    }
  }
  return (
    <ResponsiveDialog
      open
      onOpenChange={(o) => !o && onClose()}
      title={tr.holders.addTitle(role.name)}
      description={tr.holders.addHelp}
      footer={
        <>
          <Button type="button" variant="outline" className="h-10" onClick={onClose}>
            {tr.del.cancel}
          </Button>
          <Button type="button" className="h-10" disabled={busy || picked.size === 0} onClick={() => void add()}>
            {busy && <Spinner />}
            {busy ? tr.holders.adding : picked.size > 0 ? tr.holders.addSelected(picked.size) : tr.holders.add}
          </Button>
        </>
      }
    >
      <div className="grid min-w-0 grid-cols-1 gap-3 py-1" data-slot="holder-picker">
        <Input
          type="search"
          autoFocus
          autoComplete="off"
          className="h-10"
          value={text}
          onChange={(e) => setText(e.target.value)}
          aria-label={kind === 'user' ? tr.holders.searchPeople : tr.holders.searchGroups}
          placeholder={kind === 'user' ? tr.holders.searchPeople : tr.holders.searchGroups}
        />
        <div className="min-h-24 rounded-lg border" aria-live="polite">
          {q === '' ? (
            <p className="p-3 text-sm text-muted-foreground">{tr.holders.typeToSearch}</p>
          ) : failed ? (
            <p className="p-3 text-sm text-destructive">{tr.holders.loadFailed}</p>
          ) : searching ? (
            <div className="p-3">
              <Spinner />
            </div>
          ) : items.length === 0 ? (
            <p className="p-3 text-sm text-muted-foreground">{tr.holders.noResult}</p>
          ) : (
            <ul className="max-h-56 divide-y overflow-y-auto">
              {items.map((c) => {
                const already = taken.has(c.id)
                return (
                  <li key={c.id}>
                    <label
                      className={`flex min-h-11 min-w-0 cursor-pointer items-center gap-3 px-3 py-2 text-sm ${already ? 'opacity-60' : 'hover:bg-muted/50'}`}
                    >
                      <input
                        type="checkbox"
                        className="size-4 shrink-0 accent-[var(--brand)]"
                        checked={already || picked.has(c.id)}
                        disabled={already}
                        onChange={() => toggle(c)}
                      />
                      <span className="min-w-0 flex-1">
                        <span className="block truncate font-medium">{c.label}</span>
                        {c.sub && <span className="block truncate text-xs text-muted-foreground">{c.sub}</span>}
                      </span>
                      {c.suspended && <Badge variant="secondary">{tr.holders.suspended}</Badge>}
                      {already && (
                        <span className="shrink-0 text-xs text-muted-foreground">{tr.holders.alreadyHolds}</span>
                      )}
                    </label>
                  </li>
                )
              })}
            </ul>
          )}
        </div>
        <FormMessage>{error}</FormMessage>
      </div>
    </ResponsiveDialog>
  )
}
