// An organisation's custom roles (docs/api.md, "Custom roles of an organisation"): the calls and the hooks over them.
// Only the administration uses them (the role pages, the roles of a person and of a group), so they sit apart from the
// main bundle. What a space's role picker reads is spaceApi(space).roles.

import { useMutation, useQueries, useQuery, useQueryClient } from '@tanstack/react-query'
import { enc, request } from './client'
import type { CustomRole, RoleDetail, RoleInput, RoleLevel, RoleList } from './types'

export const roleKeys = {
  all: (tenant: string) => ['admin', 'roles', tenant] as const,
  list: (tenant: string) => ['admin', 'roles', tenant, 'list'] as const,
  one: (tenant: string, id: string) => ['admin', 'roles', tenant, 'one', id] as const,
}

const base = (tenant: string) => `/admin/tenants/${enc(tenant)}/roles`

export const rolesApi = {
  list: (tenant: string, level?: RoleLevel, signal?: AbortSignal) =>
    request<RoleList>(`${base(tenant)}${level ? `?level=${level}` : ''}`, { signal }),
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

// The organisation roles a person or a group holds directly. The server has no read of that (a role lists its holders,
// and the page of a person or a group would need the other way round), so it is worked out from the list: each role
// that somebody of that kind holds is read for its holders, up to 200 of them. `partial` is true while a role the person
// may hold is held by more than that many, so that its holders are not all listed.
export function useSubjectRoles(tenant: string, kind: 'user' | 'group', id: string, enabled = true) {
  const list = useRoleList(tenant, enabled)
  const held = (list.data?.roles ?? []).filter(
    (r) => r.scope === 'tenant' && (kind === 'user' ? r.people : r.groups) > 0,
  )
  const details = useQueries({
    queries: held.map((r) => ({
      queryKey: roleKeys.one(tenant, r.id),
      queryFn: ({ signal }: { signal: AbortSignal }) => rolesApi.one(tenant, r.id, signal),
      staleTime: 5_000,
    })),
  })
  const roles = held.filter((_, i) =>
    (kind === 'user' ? details[i]?.data?.holders.people : details[i]?.data?.holders.groups)?.some((h) => h.id === id),
  )
  const partial = held.some((r) => (kind === 'user' ? r.people : r.groups) > 200)
  return {
    list,
    roles,
    pending: list.isPending || details.some((d) => d.isPending),
    error: list.isError || details.some((d) => d.isError),
    partial,
    retry: () => {
      void list.refetch()
      details.forEach((d) => void d.refetch())
    },
  }
}
