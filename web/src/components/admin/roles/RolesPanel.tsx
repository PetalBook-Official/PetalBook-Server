import { useState } from 'react'
import { Pencil, Plus, Trash2, Users } from 'lucide-react'
import { useRoleList } from '@/api/roles'
import type { BuiltInOrgRole, BuiltInSpaceRole, CustomRole, RoleLevel, RoleList } from '@/api/types'
import { ErrorState, PageFallback } from '@/components/common'
import { RowMenu } from '@/components/people/RowMenu'
import { SettingsNote, SettingsSection } from '@/components/settings/SettingsParts'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { keyText } from '@/lib/roleKeys'
import { t } from '@/i18n'
import { tr } from '@/i18n/roles'
import { DeleteRoleDialog } from './DeleteRoleDialog'
import { RoleEditor, type EditorTab, type EditorTarget } from './RoleEditor'
import { useRolesAccess } from './useRolesAccess'

// The organisation's roles, at its two levels: its own (a set of its permissions, given to people and groups) and its
// spaces' (a set of a space's permissions, chosen for a member or a group of a space). The built-in roles come first,
// read only, with what each holds; then the custom ones with how many hold them. Opening one shows it, its holders and,
// for an administrator, the editor.
export function RolesPanel() {
  const { tenant, available, canManage } = useRolesAccess()
  const list = useRoleList(tenant, available)
  const [opened, setOpened] = useState<{ target: EditorTarget; tab: EditorTab } | null>(null)
  const [deleting, setDeleting] = useState<CustomRole | null>(null)

  if (!available) return <SettingsNote>{tr.offHelp}</SettingsNote>
  if (list.isPending) return <PageFallback />
  if (list.isError)
    return (
      <ErrorState message={t.fmt.labelled(tr.loadFailed, list.error.message)} onRetry={() => void list.refetch()} />
    )
  const data = list.data
  return (
    <div className="min-w-0 space-y-8" data-slot="roles-page">
      {!canManage && <SettingsNote>{tr.readOnlyNote}</SettingsNote>}
      <Level
        level="tenant"
        data={data}
        canManage={canManage}
        onOpen={(r, tab = 'role') => setOpened({ target: { mode: 'edit', role: r }, tab })}
        onCreate={() => setOpened({ target: { mode: 'create', level: 'tenant' }, tab: 'role' })}
        onDelete={setDeleting}
      />
      <Level
        level="space"
        data={data}
        canManage={canManage}
        onOpen={(r, tab = 'role') => setOpened({ target: { mode: 'edit', role: r }, tab })}
        onCreate={() => setOpened({ target: { mode: 'create', level: 'space' }, tab: 'role' })}
        onDelete={setDeleting}
      />
      {opened && (
        <RoleEditor
          tenant={tenant}
          target={opened.target}
          limits={data.limits}
          initialTab={opened.tab}
          onClose={() => setOpened(null)}
        />
      )}
      {deleting && <DeleteRoleDialog tenant={tenant} role={deleting} onClose={() => setDeleting(null)} />}
    </div>
  )
}

function Level({
  level,
  data,
  canManage,
  onOpen,
  onCreate,
  onDelete,
}: {
  level: RoleLevel
  data: RoleList
  canManage: boolean
  onOpen: (r: CustomRole, tab?: EditorTab) => void
  onCreate: () => void
  onDelete: (r: CustomRole) => void
}) {
  const org = level === 'tenant'
  const roles = data.roles.filter((r) => r.scope === level)
  const id = `roles-${level}`
  return (
    <SettingsSection
      title={org ? tr.orgTitle : tr.spaceTitle}
      id={`${id}-heading`}
      description={org ? tr.orgHelp : tr.spaceHelp}
    >
      <div data-slot={id} className="grid min-w-0 grid-cols-1 gap-4">
        <div className="grid grid-cols-1 gap-2">
          <h4 className="text-xs font-medium text-muted-foreground">{tr.builtIn}</h4>
          <ul className="divide-y rounded-lg border" data-slot={`${id}-builtin`}>
            {org
              ? data.builtIn.map((r) => <BuiltInOrg key={r.name} role={r} />)
              : data.spaceBuiltIn.map((r) => <BuiltInSpace key={r.name} role={r} />)}
          </ul>
          <p className="text-xs text-muted-foreground">{tr.builtInHelp}</p>
        </div>
        <div className="grid grid-cols-1 gap-2">
          <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
            <h4 className="text-xs font-medium text-muted-foreground">
              {tr.customHeading} <span className="tabular-nums">({roles.length})</span>
            </h4>
            {canManage && (
              <Button type="button" className="h-10" onClick={onCreate} data-slot={`${id}-create`}>
                <Plus aria-hidden="true" />
                {org ? tr.createOrg : tr.createSpace}
              </Button>
            )}
          </div>
          {roles.length === 0 ? (
            <p className="rounded-lg border border-dashed p-4 text-sm text-muted-foreground">{tr.none}</p>
          ) : (
            <ul className="divide-y rounded-lg border" data-slot={`${id}-custom`}>
              {roles.map((r) => (
                <li
                  key={r.id}
                  data-role={r.id}
                  className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 px-3 py-2"
                >
                  <div className="min-w-0 flex-1 basis-48">
                    <div className="truncate text-sm font-medium" title={r.name}>
                      {r.name}
                    </div>
                    {r.description && <div className="truncate text-xs text-muted-foreground">{r.description}</div>}
                    <div className="mt-0.5 flex min-w-0 flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-muted-foreground">
                      <span>{tr.keysCount(r.keys.length)}</span>
                      <span data-slot="role-holders">
                        {org ? tr.heldBy(r.people, r.groups) : tr.spaceHolders(r.people, r.groups, r.spaces ?? 0)}
                      </span>
                    </div>
                  </div>
                  <Button
                    type="button"
                    variant="outline"
                    className="h-10 shrink-0"
                    aria-label={t.fmt.labelled(canManage ? tr.edit : tr.open, r.name)}
                    onClick={() => onOpen(r)}
                  >
                    {canManage ? tr.edit : tr.open}
                  </Button>
                  {canManage && (
                    <RowMenu
                      label={t.fmt.labelled(tr.more, r.name)}
                      actions={[
                        { label: tr.edit, icon: <Pencil />, onSelect: () => onOpen(r) },
                        // The holders of an organisation role; a space role's are the members and groups of spaces.
                        ...(org
                          ? [
                              {
                                label: tr.holders.title,
                                icon: <Users />,
                                onSelect: () => onOpen(r, 'holders' as const),
                              },
                            ]
                          : []),
                        {
                          label: tr.delete,
                          icon: <Trash2 />,
                          destructive: true,
                          separated: true,
                          onSelect: () => onDelete(r),
                        },
                      ]}
                    />
                  )}
                </li>
              ))}
            </ul>
          )}
          {roles.length > 0 && <p className="text-xs text-muted-foreground">{tr.limit(data.limits.roles)}</p>}
        </div>
      </div>
    </SettingsSection>
  )
}

// A built-in role of the organisation: its name, how many permissions it holds, and which (opened on demand).
function BuiltInOrg({ role }: { role: BuiltInOrgRole }) {
  return (
    <li className="min-w-0" data-builtin={role.name}>
      <details className="group">
        <summary className="flex min-h-11 min-w-0 cursor-pointer list-none flex-wrap items-center gap-x-3 gap-y-1 px-3 py-2 outline-none focus-visible:bg-muted/50 [&::-webkit-details-marker]:hidden">
          <span className="min-w-0 flex-1 basis-32 truncate text-sm font-medium">{t.roles[role.name]}</span>
          <span className="min-w-0 text-xs text-muted-foreground">
            {role.keys.length === 0 ? tr.builtInNothing : tr.builtInHolds(role.keys.length)}
          </span>
        </summary>
        {role.keys.length > 0 && (
          <ul className="grid grid-cols-1 gap-1.5 border-t bg-muted/30 px-3 py-2 text-xs text-muted-foreground">
            {role.keys.map((k) => (
              <li key={k} className="min-w-0 break-words">
                {keyText(k)}
              </li>
            ))}
          </ul>
        )}
      </details>
    </li>
  )
}

function BuiltInSpace({ role }: { role: BuiltInSpaceRole }) {
  return (
    <li className="flex min-h-11 min-w-0 flex-wrap items-center gap-x-3 gap-y-1 px-3 py-2" data-builtin={role.name}>
      <span className="min-w-0 flex-1 basis-32 truncate text-sm font-medium">{t.roles[role.name]}</span>
      <span className="flex min-w-0 flex-wrap gap-1">
        {role.permissions.map((p) => (
          <Badge key={p} variant="outline">
            {tr.perm[p]}
          </Badge>
        ))}
      </span>
    </li>
  )
}
