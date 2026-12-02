// How a role held in a space is named. The server stores a built-in role's name or the id of a space role of the
// organisation; the name of a custom one is read from the role list (which only whoever manages members may read), and
// without it the words say what the role gives.

import type { Permission, RoleRef } from '@/api/types'
import { t } from '@/i18n'
import { tr } from '@/i18n/roles'

const BUILT_IN = new Set(['owner', 'editor', 'viewer'])
export const isBuiltInRole = (role: RoleRef): boolean => BUILT_IN.has(role)

export type RoleNames = ReadonlyMap<string, string>

// "Read, Edit" for a role whose name is not known.
export const permissionWords = (perms: readonly Permission[]): string => perms.map((p) => tr.perm[p]).join(' · ')

// The name of a role held in a space. The server says a custom role's name beside its id (`roleName`, to everyone who
// sees the list of members), so that is what is shown; `names` (the role list, for whoever manages members) fills in
// for an answer that does not carry it. An id no role has any more is shown as "Custom role". A role of "" is the
// union of several that no single role holds exactly: the words say what it gives.
export function spaceRoleName(
  role: RoleRef,
  perms: readonly Permission[] = [],
  names?: RoleNames,
  roleName?: string,
): string {
  if (isBuiltInRole(role)) return t.roles[role as keyof typeof t.roles]
  if (role === '') return perms.length > 0 ? `${tr.space.custom} (${permissionWords(perms)})` : ''
  return roleName || names?.get(role) || tr.space.unknown
}
