import { useMemo, useState } from 'react'
import { Link } from 'react-router'
import {
  Ban,
  CircleCheck,
  Ellipsis,
  Search,
  ShieldAlert,
  ShieldCheck,
  ShieldOff,
  TriangleAlert,
  UserMinus,
  UserPlus,
  BadgeCheck,
} from 'lucide-react'
import { useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { adminApi, useJoinRequests, useOrgMembersPage } from '@/api/admin'
import { ApiError } from '@/api/client'
import { keys, useSession } from '@/api/hooks'
import type { MemberState, OrgMember, OrgMembersParams, Role } from '@/api/types'
import { FormMessage } from '@/components/auth/Field'
import { TakeOutDialog } from '@/components/organizations/TakeOutDialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { DataTable, type Column } from '@/components/ui/data-table'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import { NativeSelect } from '@/components/ui/native-select'
import { absoluteTime } from '@/lib/time'
import { can, isAdminAccount } from '@/lib/access'
import { useCursorPages } from '@/lib/useCursorPages'
import { useDebounced } from '@/lib/useDebounced'
import { useTablePrefs } from '@/lib/tablePrefs'
import { useInScope } from '@/lib/scopedClient'
import { t } from '@/i18n'
import { tc } from '@/i18n/console'
import { AdminPageActions } from '../AdminPageHeader'
import { useAdminPaths } from '../TenantScope'
import { Avatar } from './Avatar'
import { EmergencyDialog } from './EmergencyDialog'
import { PersonRolesDialog } from '../roles/SubjectRoles'
import { useRolesAccess } from '../roles/useRolesAccess'
import { tr } from '@/i18n/roles'

// An organization's members (3.7). An organization manages memberships only: the role, the suspension and the removal
// of a person's place in it. The account itself (its name, address, password, sign-in methods, tokens) is the person's,
// and the site's administrators look after it, so no control of it is offered here and the server refuses it anyway
// (403 account_not_held).

const ROLES: readonly Role[] = ['admin', 'member', 'viewer']
const tm = tc.members

const viaLabel = (via: string): string => (tm.via as Record<string, string>)[via] ?? via

const explain = (e: unknown): string => (e instanceof ApiError ? e.message || tm.changeFailed : tm.changeFailed)

export function MembersList({ tenant }: { tenant: string }) {
  const me = useSession().data?.user
  // What the person holds in this organization: who may only read is not offered the writes.
  const canManage = can(me, 'tenant.users.manage')
  const canInvite = can(me, 'tenant.invites.manage')
  // Designating an emergency account changes how the organization is entered: its settings' key.
  const canSettings = can(me, 'tenant.settings.write')
  const { path: adminPath } = useAdminPaths()
  const qc = useQueryClient()
  const inScope = useInScope()
  const prefs = useTablePrefs('members')
  const [text, setText] = useState('')
  const q = useDebounced(text.trim(), 300)
  const [role, setRole] = useState<'' | Role>('')
  const [state, setState] = useState<'' | MemberState>('')
  // Whether the organisation's custom roles are offered here (on, and the person may read them), and whose are open.
  const rolesOn = useRolesAccess().available
  const [rolesOf, setRolesOf] = useState<OrgMember | null>(null)
  const [removing, setRemoving] = useState<OrgMember | null>(null)
  const [designating, setDesignating] = useState<{ member: OrgMember; on: boolean } | null>(null)
  const [busy, setBusy] = useState<string | null>(null)
  const [error, setError] = useState('')

  const params: OrgMembersParams = {
    q: q || undefined,
    role: role || undefined,
    state: state || undefined,
    sort: 'name',
    limit: prefs.prefs.pageSize,
  }
  const pages = useCursorPages(JSON.stringify(params))
  const list = useOrgMembersPage(tenant, { ...params, cursor: pages.cursor || undefined })
  const rows = list.data?.members ?? []
  const next = list.data?.next ?? ''
  // The emergency accounts are counted among the organization's administrators, not among the rows of this page.
  const admins = useOrgMembersPage(tenant, { role: 'admin', sort: 'name', limit: 200 })
  const emergencyRows = (admins.data?.members ?? []).filter((m) => m.emergency)
  // People who asked to join by an address on the organization's domain wait for a decision, which is made on the
  // sign-in page; the members page says that some wait. (An administrator without the key is refused: nothing shown.)
  const waiting = useJoinRequests(canSettings ? tenant : '', false)
  const waitingCount = waiting.data?.pages.flatMap((p) => p.items).length ?? 0
  const waitingMore = (waiting.data?.pages.at(-1)?.next ?? null) !== null

  const reload = () => {
    void qc.invalidateQueries({ queryKey: keys.users })
    // Where the console may act for a person follows their role.
    void qc.invalidateQueries({ queryKey: keys.consoleScopes })
  }
  const change = async (m: OrgMember, input: { role?: Role; state?: MemberState }, done: string) => {
    setBusy(m.userId)
    setError('')
    try {
      await inScope(() => adminApi.patchOrgMember(tenant, m.userId, input))
      toast.success(done)
    } catch (e) {
      setError(explain(e))
    } finally {
      setBusy(null)
      reload()
    }
  }
  const columns = useMemo<Column<OrgMember>[]>(
    () => [
      {
        id: 'member',
        header: tm.cols.member,
        required: true,
        min: 150,
        weight: 3,
        cell: (m) => (
          <div className="flex min-w-0 items-center gap-3">
            <Avatar name={m.name} />
            <div className="min-w-0">
              <div className="flex min-w-0 items-center gap-1.5">
                <span className="truncate font-medium">{m.name}</span>
                {m.you && <span className="shrink-0 text-xs text-muted-foreground">{tm.you}</span>}
              </div>
              <div className="truncate text-xs text-muted-foreground">{m.username}</div>
              {m.state === 'suspended' && (
                // The state column is among the first to go when the table is narrow: the one thing that matters is
                // not lost. The badge is here exactly while the table has no state column (it follows the table's
                // own header, so the two never disagree, whatever the pane's width or the person's column choice).
                <Badge
                  variant="secondary"
                  className="mt-0.5 [[data-slot=data-table]:has(th[data-column=state])_&]:hidden"
                >
                  {tm.stateSuspended}
                </Badge>
              )}
            </div>
          </div>
        ),
      },
      {
        id: 'role',
        header: tm.cols.role,
        min: 130,
        weight: 1.2,
        priority: 1,
        cell: (m) =>
          canManage ? (
            <NativeSelect
              className="h-9 w-full max-w-40 min-w-28"
              aria-label={tm.roleOf(m.name)}
              value={m.role}
              disabled={busy === m.userId}
              onChange={(e) => {
                const r = e.target.value as Role
                void change(m, { role: r }, tm.roleChanged(m.name, t.roles[r]))
              }}
            >
              {ROLES.map((r) => (
                <option key={r} value={r}>
                  {t.roles[r]}
                </option>
              ))}
            </NativeSelect>
          ) : (
            <span>{t.roles[m.role]}</span>
          ),
      },
      {
        id: 'state',
        header: tm.cols.state,
        min: 100,
        weight: 1,
        priority: 1,
        cell: (m) => (
          <span className="flex flex-wrap items-center gap-1.5">
            {m.state === 'suspended' ? (
              <Badge variant="secondary">{tm.stateSuspended}</Badge>
            ) : (
              <span className="text-muted-foreground">{tm.stateActive}</span>
            )}
            {m.emergency && <Badge variant="outline">{tm.emergency}</Badge>}
            {m.emergency && !m.ready && (
              // Its owner may lose a password or a passkey (the account is theirs): the flag stays, and it says so.
              <Badge variant="destructive" title={tm.notReadyHint}>
                {tm.notReady}
              </Badge>
            )}
            {m.disabled && <Badge variant="outline">{tm.accountDisabled}</Badge>}
          </span>
        ),
      },
      { id: 'email', header: tm.cols.email, min: 150, weight: 2, priority: 3, cell: (m) => m.email },
      { id: 'via', header: tm.cols.via, min: 120, weight: 1.2, priority: 4, cell: (m) => viaLabel(m.via) },
      {
        id: 'joined',
        header: tm.cols.joined,
        min: 165,
        weight: 1.5,
        priority: 5,
        cell: (m) => <time dateTime={m.joined}>{absoluteTime(m.joined)}</time>,
      },
    ],
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [canManage, busy, tenant],
  )

  return (
    <div className="min-w-0 space-y-4">
      <p className="text-sm text-muted-foreground" data-slot="members-note">
        {tm.note}
      </p>
      <div className="flex flex-wrap items-center gap-2" role="search">
        <div className="relative w-full max-w-[15rem] min-w-0 @max-xl:max-w-none">
          <Search
            aria-hidden="true"
            className="pointer-events-none absolute top-1/2 left-2.5 size-4 -translate-y-1/2 text-muted-foreground"
          />
          <Input
            type="search"
            value={text}
            onChange={(e) => setText(e.target.value)}
            placeholder={tm.searchPlaceholder}
            aria-label={tm.search}
            className="h-10 pl-8"
            autoComplete="off"
          />
        </div>
        <div className="w-36 @max-xl:w-[calc(50%-0.25rem)]">
          <NativeSelect
            className="h-10"
            aria-label={tm.role}
            value={role}
            onChange={(e) => setRole(e.target.value as typeof role)}
          >
            <option value="">{tm.roleAll}</option>
            <option value="member">{tm.roleMember}</option>
            <option value="viewer">{tm.roleViewer}</option>
            <option value="admin">{tm.roleAdmin}</option>
          </NativeSelect>
        </div>
        <div className="w-36 @max-xl:w-[calc(50%-0.25rem)]">
          <NativeSelect
            className="h-10"
            aria-label={tm.state}
            value={state}
            onChange={(e) => setState(e.target.value as typeof state)}
          >
            <option value="">{tm.stateAll}</option>
            <option value="active">{tm.stateActive}</option>
            <option value="suspended">{tm.stateSuspended}</option>
          </NativeSelect>
        </div>
        {canInvite && (
          <AdminPageActions>
            <Button className="h-10" render={<Link to={adminPath('users', 'invites')} />} nativeButton={false}>
              <UserPlus aria-hidden="true" />
              {tc.users.invite}
            </Button>
          </AdminPageActions>
        )}
      </div>
      <FormMessage>{error}</FormMessage>
      {waitingCount > 0 && (
        <p
          data-slot="members-waiting"
          className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 rounded-lg border bg-muted/40 p-3 text-sm"
        >
          <span className="min-w-0">{tm.waiting(waitingCount, waitingMore)}</span>
          <Link
            to={adminPath('settings', 'signin')}
            className="inline-flex min-h-11 shrink-0 items-center underline underline-offset-4 sm:min-h-0"
          >
            {tm.waitingReview}
          </Link>
        </p>
      )}
      <section
        aria-labelledby="emergency-accounts"
        data-slot="emergency-accounts"
        className="min-w-0 space-y-2 rounded-lg border p-3"
      >
        <h2 id="emergency-accounts" className="flex flex-wrap items-center gap-2 text-sm font-medium">
          <ShieldAlert className="size-4 shrink-0" aria-hidden="true" />
          {tm.emergencyTitle}
          <Badge variant="outline">{tm.emergencyCount(emergencyRows.length)}</Badge>
        </h2>
        <p className="text-sm text-muted-foreground">{tm.emergencyHelp}</p>
        {admins.data?.emergencyWarning && (
          <p role="alert" className="flex items-start gap-2 text-sm font-medium text-destructive">
            <TriangleAlert className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
            {tm.emergencyRequired}
          </p>
        )}
        {emergencyRows.length === 0 && admins.isSuccess && !admins.data?.emergencyWarning && (
          <p role="status" className="flex items-start gap-2 text-sm text-amber-700 dark:text-amber-400">
            <TriangleAlert className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
            {tm.emergencyNone}
          </p>
        )}
        {emergencyRows.length > 0 && (
          <ul className="flex flex-wrap gap-x-4 gap-y-1 text-sm">
            {emergencyRows.map((m) => (
              <li key={m.userId} className="flex min-w-0 items-center gap-1.5">
                {m.ready ? (
                  <ShieldCheck className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                ) : (
                  <ShieldOff className="size-4 shrink-0 text-destructive" aria-hidden="true" />
                )}
                <span className="truncate">{m.name}</span>
                {!m.ready && <span className="text-xs text-destructive">{tm.notReady}</span>}
              </li>
            ))}
          </ul>
        )}
      </section>
      <DataTable
        prefs={prefs}
        columns={columns}
        rows={rows}
        rowId={(m) => m.userId}
        rowLabel={(m) => m.name}
        rowAttrs={(m) => ({ 'data-member': m.userId })}
        loading={list.isPending}
        fetching={list.isFetching && !list.isPending}
        error={list.isError ? t.fmt.labelled(tm.loadFailed, list.error.message) : undefined}
        onRetry={() => void list.refetch()}
        empty={q || role || state ? tm.noMatch : tm.empty}
        paging={{
          page: pages.page,
          hasPrev: pages.hasPrev,
          hasNext: next !== '',
          onPrev: pages.prev,
          onNext: () => pages.next(next),
        }}
        actions={(m) =>
          canManage || canSettings || rolesOn ? (
            <DropdownMenu>
              <DropdownMenuTrigger
                aria-label={t.fmt.labelled(tm.more, m.name)}
                className="inline-flex size-10 items-center justify-center rounded-md text-muted-foreground outline-none transition-colors hover:bg-muted hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring/50 data-popup-open:bg-muted"
              >
                <Ellipsis className="size-4" aria-hidden="true" />
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" className="min-w-44">
                {rolesOn && (
                  <>
                    <DropdownMenuItem className="min-h-10" onClick={() => setRolesOf(m)}>
                      <BadgeCheck />
                      {tr.subject.manage}
                    </DropdownMenuItem>
                    {(canManage || canSettings) && <DropdownMenuSeparator />}
                  </>
                )}
                {canSettings && isAdminAccount(m) && m.state === 'active' && (
                  <>
                    <DropdownMenuItem
                      className="min-h-10"
                      disabled={!m.emergency && !m.ready}
                      onClick={() => setDesignating({ member: m, on: !m.emergency })}
                    >
                      {m.emergency ? <ShieldOff /> : <ShieldAlert />}
                      <span className="min-w-0">
                        {m.emergency ? tm.releaseEmergency : tm.makeEmergency}
                        {!m.emergency && !m.ready && (
                          <span className="block text-xs text-muted-foreground">{tm.notReadyHint}</span>
                        )}
                      </span>
                    </DropdownMenuItem>
                    {canManage && <DropdownMenuSeparator />}
                  </>
                )}
                {canManage &&
                  (m.state === 'suspended' ? (
                    <DropdownMenuItem
                      className="min-h-10"
                      disabled={busy === m.userId}
                      onClick={() => void change(m, { state: 'active' }, tm.resumed(m.name))}
                    >
                      <CircleCheck />
                      {tm.resume}
                    </DropdownMenuItem>
                  ) : (
                    <DropdownMenuItem
                      className="min-h-10"
                      disabled={busy === m.userId}
                      onClick={() => void change(m, { state: 'suspended' }, tm.suspended(m.name))}
                    >
                      <Ban />
                      {tm.suspend}
                    </DropdownMenuItem>
                  ))}
                {canManage && (
                  <>
                    <DropdownMenuSeparator />
                    <DropdownMenuItem className="min-h-10 text-destructive" onClick={() => setRemoving(m)}>
                      <UserMinus />
                      {tm.remove}
                    </DropdownMenuItem>
                  </>
                )}
              </DropdownMenuContent>
            </DropdownMenu>
          ) : undefined
        }
      />
      {rolesOf && <PersonRolesDialog member={rolesOf} onClose={() => setRolesOf(null)} />}
      {designating && (
        <EmergencyDialog
          tenant={tenant}
          member={designating.member}
          on={designating.on}
          onClose={() => setDesignating(null)}
        />
      )}
      {removing && (
        <TakeOutDialog
          tenant={tenant}
          tenantName=""
          user={removing.userId}
          name={removing.name}
          onClose={() => setRemoving(null)}
          onDone={reload}
        />
      )}
    </div>
  )
}
