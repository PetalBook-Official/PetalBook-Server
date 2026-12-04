import { useId, useState } from 'react'
import { Plus, Trash2 } from 'lucide-react'
import { toast } from 'sonner'
import { useGrantRole, useRevokeRole, useSubjectRoles } from '@/api/roles'
import type { HeldRole, OrgMember } from '@/api/types'
import { FormMessage } from '@/components/auth/Field'
import { ErrorState, PageFallback, Spinner } from '@/components/common'
import { ResponsiveDialog } from '@/components/people/ResponsiveDialog'
import { RowMenu } from '@/components/people/RowMenu'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { NativeSelect } from '@/components/ui/native-select'
import { t } from '@/i18n'
import { tr } from '@/i18n/roles'
import { roleError, useRolesAccess } from './useRolesAccess'

// The organisation roles a person or a group holds directly, with a way to give one more and to take one back (only for
// whoever holds `tenant.roles.manage`: the others read them).
export function SubjectRoles({
  tenant,
  kind,
  id,
  name,
  canManage,
}: {
  tenant: string
  kind: 'user' | 'group'
  id: string
  name: string
  canManage: boolean
}) {
  const subject = useSubjectRoles(tenant, kind, id)
  const grant = useGrantRole(tenant)
  const revoke = useRevokeRole(tenant)
  const [choice, setChoice] = useState('')
  const [error, setError] = useState('')
  const selectId = useId()
  if (subject.pending) return <PageFallback />
  if (subject.error) return <ErrorState message={tr.subject.loadFailed} onRetry={subject.retry} />
  const all = (subject.list.data?.roles ?? []).filter((r) => r.scope === 'tenant')
  // What is held directly is taken back here; what a group gives is the group's to take back.
  const addable = all.filter((r) => !subject.roles.some((x) => x.id === r.id && x.direct))
  const limits = subject.list.data?.limits
  const give = async () => {
    const role = all.find((r) => r.id === choice)
    if (!role || grant.isPending) return
    setError('')
    try {
      await grant.mutateAsync({ id: role.id, kind, subject: id })
      toast.success(tr.subject.added(role.name))
      setChoice('')
    } catch (e) {
      setError(roleError(e))
    }
  }
  const take = async (role: HeldRole) => {
    setError('')
    try {
      await revoke.mutateAsync({ id: role.id, kind, subject: id })
      toast.success(tr.subject.removed(role.name))
    } catch (e) {
      setError(roleError(e))
    }
  }
  return (
    <div
      className="grid min-w-0 grid-cols-1 gap-3"
      data-slot="subject-roles"
      data-subject={id}
      aria-label={tr.subject.openFor(name)}
    >
      <p className="text-xs text-muted-foreground">
        {kind === 'user' ? tr.subject.personHelp(name) : tr.subject.groupHelp}
      </p>
      {subject.roles.length === 0 ? (
        <p className="text-sm text-muted-foreground">{tr.subject.none}</p>
      ) : (
        <ul className="divide-y rounded-lg border">
          {subject.roles.map((r) => (
            <li key={r.id} data-role={r.id} className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 px-3 py-1.5">
              <div className="min-w-0 flex-1 basis-40">
                <div className="truncate text-sm font-medium" title={r.name}>
                  {r.name}
                </div>
                <div className="truncate text-xs text-muted-foreground">
                  {r.description || tr.keysCount(r.keys.length)}
                </div>
                {r.viaGroups.length > 0 && (
                  <div
                    className="truncate text-xs text-muted-foreground"
                    data-via-groups
                    title={tr.subject.viaGroup(r.viaGroups.map((g) => g.name).join(', '))}
                  >
                    {tr.subject.viaGroup(r.viaGroups.map((g) => g.name).join(', '))}
                  </div>
                )}
              </div>
              {canManage && r.direct && (
                <RowMenu
                  label={t.fmt.labelled(tr.subject.remove, r.name)}
                  actions={[
                    {
                      label: tr.subject.remove,
                      icon: <Trash2 />,
                      destructive: true,
                      disabled: revoke.isPending,
                      onSelect: () => void take(r),
                    },
                  ]}
                />
              )}
            </li>
          ))}
        </ul>
      )}
      {canManage &&
        (addable.length === 0 ? (
          <p className="text-xs text-muted-foreground">{tr.subject.noneLeft}</p>
        ) : (
          <div className="grid grid-cols-1 gap-1.5">
            <Label htmlFor={selectId}>{tr.subject.add}</Label>
            <div className="flex min-w-0 flex-wrap items-center gap-2">
              <div className="min-w-40 flex-1">
                <NativeSelect id={selectId} className="h-10" value={choice} onChange={(e) => setChoice(e.target.value)}>
                  <option value="">{tr.subject.pick}</option>
                  {addable.map((r) => (
                    <option key={r.id} value={r.id}>
                      {r.name}
                    </option>
                  ))}
                </NativeSelect>
              </div>
              <Button
                type="button"
                className="h-10"
                disabled={choice === '' || grant.isPending}
                onClick={() => void give()}
              >
                {grant.isPending ? <Spinner /> : <Plus aria-hidden="true" />}
                {grant.isPending ? tr.subject.adding : tr.subject.confirm}
              </Button>
            </div>
            {kind === 'user' && limits && (
              <p className="text-xs text-muted-foreground">{tr.subject.limit(limits.perPerson)}</p>
            )}
          </div>
        ))}
      <FormMessage>{error}</FormMessage>
    </div>
  )
}

// A member's roles, from the row of the members list (an organisation's console has no page of a person: the account is
// theirs, and the organisation manages the membership).
export function PersonRolesDialog({ member, onClose }: { member: OrgMember; onClose: () => void }) {
  const { tenant, canManage } = useRolesAccess()
  return (
    <ResponsiveDialog
      open
      onOpenChange={(o) => !o && onClose()}
      title={tr.subject.openFor(member.name)}
      footer={
        <Button type="button" variant="outline" className="h-10" onClick={onClose}>
          {tr.subject.close}
        </Button>
      }
    >
      <div className="py-1">
        <SubjectRoles tenant={tenant} kind="user" id={member.userId} name={member.name} canManage={canManage} />
      </div>
    </ResponsiveDialog>
  )
}

// The roles section of a group's dialog.
export function GroupRoles({ id, name }: { id: string; name: string }) {
  const { tenant, available, canManage } = useRolesAccess()
  if (!available) return null
  return (
    <section className="grid min-w-0 grid-cols-1 gap-3" aria-labelledby={`group-roles-${id}`}>
      <h3 id={`group-roles-${id}`} className="text-sm font-semibold">
        {tr.subject.title}
      </h3>
      <SubjectRoles tenant={tenant} kind="group" id={id} name={name} canManage={canManage} />
    </section>
  )
}
