import { useMemo } from 'react'
import { useSpaceRoles } from '@/api/hooks'
import type { Permission, RoleRef, SpaceRole, SpaceRoleChoice } from '@/api/types'
import type { RoleOption } from '@/components/people/csvImport'
import { NativeSelect } from '@/components/ui/native-select'
import { spaceRoleName, type RoleNames } from '@/lib/roleNames'
import { t } from '@/i18n'
import { tr } from '@/i18n/roles'

// The built-in roles of a space, from the one with the most to the one with the least.
export const BUILT_IN_ROLES: readonly SpaceRole[] = ['owner', 'editor', 'viewer']

// What may be chosen as a role in a space. Whoever manages its members asks the server (the built-in roles, then the
// organisation's space roles, each with whether the caller may give it); everyone else, and a personal space, has the
// three built-in roles and no names for custom ones.
export function useSpaceRoleChoices(space: string, manage: boolean) {
  const q = useSpaceRoles(space, manage)
  return useMemo(() => {
    const fromServer = q.data?.roles
    const choices: SpaceRoleChoice[] =
      fromServer ??
      BUILT_IN_ROLES.map((r) => ({
        id: r,
        name: r,
        description: '',
        builtIn: true,
        permissions: [] as Permission[],
        assignable: true,
      }))
    const names: RoleNames = new Map(choices.filter((c) => !c.builtIn).map((c) => [c.id, c.name]))
    const options: RoleOption[] = choices.map((c) => ({
      value: c.id,
      label: c.builtIn ? t.roles[c.id as SpaceRole] : c.name,
      disabled: !c.assignable,
      title: c.assignable ? undefined : tr.space.notAssignable,
    }))
    return { choices, names, options, custom: choices.some((c) => !c.builtIn) }
  }, [q.data])
}

// The role to start from in a list of options: the wanted one if it may be given, else the first that may.
export function startRole(options: readonly RoleOption[], want: string): string {
  return (options.find((o) => o.value === want && !o.disabled) ?? options.find((o) => !o.disabled))?.value ?? want
}

// The select of a member's or a group's role. With the organisation's own roles the choices are in two groups; a choice
// the caller may not give is listed, disabled, with the reason; a role held that is not among the choices (one that no
// longer exists) is shown as it is.
export function SpaceRoleSelect({
  value,
  roleName,
  permissions,
  choices,
  names,
  custom,
  label,
  disabled,
  onChange,
}: {
  value: RoleRef
  // The name the server says for a custom role held.
  roleName?: string
  permissions: readonly Permission[]
  choices: readonly SpaceRoleChoice[]
  names: RoleNames
  custom: boolean
  label: string
  disabled?: boolean
  onChange: (role: RoleRef) => void
}) {
  const listed = choices.some((c) => c.id === value)
  const option = (c: SpaceRoleChoice) => (
    <option
      key={c.id}
      value={c.id}
      disabled={!c.assignable && c.id !== value}
      title={c.assignable ? undefined : tr.space.notAssignable}
    >
      {c.builtIn ? t.roles[c.id as SpaceRole] : c.name}
    </option>
  )
  return (
    <NativeSelect
      className="h-10"
      aria-label={label}
      value={value}
      disabled={disabled}
      onChange={(e) => onChange(e.target.value)}
    >
      {!listed && <option value={value}>{spaceRoleName(value, permissions, names, roleName)}</option>}
      {custom ? (
        <>
          <optgroup label={tr.space.builtInGroup}>{choices.filter((c) => c.builtIn).map(option)}</optgroup>
          <optgroup label={tr.space.customGroup}>{choices.filter((c) => !c.builtIn).map(option)}</optgroup>
        </>
      ) : (
        choices.map(option)
      )}
    </NativeSelect>
  )
}
