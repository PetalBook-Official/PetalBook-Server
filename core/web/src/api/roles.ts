// An organisation's custom roles (docs/api.md, "Custom roles of an organisation"): the calls and the hooks over them.
// Only the administration uses them (the role pages, the roles of a person and of a group), so they sit apart from the
// main bundle. What a space's role picker reads is spaceApi(space).roles.

import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { enc, request } from './client'
import type { CustomRole, HeldRoleList, RoleDetail, RoleInput, RoleLevel, RoleList } from './types'

export const roleKeys = {
  all: (tenant: string) => ['admin', 'roles', tenant] as const,
  list: (tenant: string) => ['admin', 'roles', tenant, 'list'] as const,
  one: (tenant: string, id: string) => ['admin', 'roles', tenant, 'one', id] as const,
  held: (tenant: string, kind: 'user' | 'group', id: string) => ['admin', 'roles', tenant, 'held', kind, id] as const,
}

const base = (tenant: string) => `/admin/tenants/${enc(tenant)}/roles`

export const rolesApi = {
  list: (tenant: string, level?: RoleLevel, signal?: AbortSignal) =>
    request<RoleList>(`${base(tenant)}${level ? `?level=${level}` : ''}`, { signal }),
  heldBy: (tenant: string, kind: 'user' | 'group', id: string, signal?: AbortSignal) =>
    request<HeldRoleList>(`${base(tenant)}?heldBy=${kind}:${enc(id)}`, { signal }),
  one: (tenant: string, id: string, signal?: AbortSignal) =>
    request<RoleDetail>(`${base(tenant)}/${enc(id)}`, { signal }),
  create: (tenant: string, input: RoleInput) =>
    request<{ role: CustomRole }>(base(tenant), { method: 'POST', body: input }),
  update: (tenant: string, id: string, input: RoleInput) =>
    request<{ role: CustomRole }>(`${base(tenant)}/${enc(id)}`, { method: 'PATCH', body: input }),
  // A space role that members or groups hold needs the built-in role they get instead.
  remove: (tenant: string, id: string, replaceWith?: 'viewer' | 'editor') =>
    request<void>(`${base(tenant)}/${enc(id)}${replaceWith ? `?replaceWith=${replaceWith}` : ''}`, {
      method: 'DELETE',
    }),
  grant: (tenant: string, id: string, kind: 'user' | 'group', subject: string) =>
    request<void>(`${base(tenant)}/${enc(id)}/holders/${kind}/${enc(subject)}`, { method: 'PUT' }),
  revoke: (tenant: string, id: string, kind: 'user' | 'group', subject: string) =>
    request<void>(`${base(tenant)}/${enc(id)}/holders/${kind}/${enc(subject)}`, { method: 'DELETE' }),
}

// Both levels, with the built-in roles and the limits. `enabled` false: nothing is asked (a capability that is off
// answers 403 feature_off, and a person without the key is refused).
export function useRoleList(tenant: string, enabled = true) {
  return useQuery({
    queryKey: roleKeys.list(tenant),
    queryFn: ({ signal }) => rolesApi.list(tenant, undefined, signal),
    enabled: enabled && tenant !== '',
    staleTime: 10_000,
  })
}

// One role with its holders (at most 200 of each).
export function useRoleDetail(tenant: string, id: string, enabled = true) {
  return useQuery({
    queryKey: roleKeys.one(tenant, id),
    queryFn: ({ signal }) => rolesApi.one(tenant, id, signal),
    enabled: enabled && tenant !== '' && id !== '',
    staleTime: 5_000,
  })
}

// Any change of roles changes the lists (the counts) and the roles' holders; what a person is allowed to do follows
// their roles, so the people's lists and the session are read again where they show it.
function useRolesChanged(tenant: string) {
  const qc = useQueryClient()
  return () => qc.invalidateQueries({ queryKey: roleKeys.all(tenant) })
}

export function useCreateRole(tenant: string) {
  const changed = useRolesChanged(tenant)
  return useMutation({ mutationFn: (input: RoleInput) => rolesApi.create(tenant, input), onSuccess: changed })
}
export function useUpdateRole(tenant: string) {
  const changed = useRolesChanged(tenant)
  return useMutation({
    mutationFn: ({ id, ...input }: RoleInput & { id: string }) => rolesApi.update(tenant, id, input),
    onSuccess: changed,
  })
}
export function useDeleteRole(tenant: string) {
  const changed = useRolesChanged(tenant)
  return useMutation({
    mutationFn: ({ id, replaceWith }: { id: string; replaceWith?: 'viewer' | 'editor' }) =>
      rolesApi.remove(tenant, id, replaceWith),
    onSuccess: changed,
  })
}
export function useGrantRole(tenant: string) {
  const changed = useRolesChanged(tenant)
  return useMutation({
    mutationFn: ({ id, kind, subject }: { id: string; kind: 'user' | 'group'; subject: string }) =>
      rolesApi.grant(tenant, id, kind, subject),
    onSuccess: changed,
  })
}
export function useRevokeRole(tenant: string) {
  const changed = useRolesChanged(tenant)
  return useMutation({
    mutationFn: ({ id, kind, subject }: { id: string; kind: 'user' | 'group'; subject: string }) =>
      rolesApi.revoke(tenant, id, kind, subject),
    onSuccess: changed,
  })
}

// The organisation roles a person or a group holds, in one read (`?heldBy=`): the ones given to them (`direct`) and, for a
// person, the ones their groups give (`viaGroups`, read only here). The list of all roles is read beside it for what may
// still be added.
export function useSubjectRoles(tenant: string, kind: 'user' | 'group', id: string, enabled = true) {
  const list = useRoleList(tenant, enabled)
  const held = useQuery({
    queryKey: roleKeys.held(tenant, kind, id),
    queryFn: ({ signal }) => rolesApi.heldBy(tenant, kind, id, signal),
    enabled: enabled && tenant !== '' && id !== '',
    staleTime: 5_000,
  })
  return {
    list,
    roles: held.data?.roles ?? [],
    pending: list.isPending || held.isPending,
    error: list.isError || held.isError,
    retry: () => {
      void list.refetch()
      void held.refetch()
    },
  }
}
