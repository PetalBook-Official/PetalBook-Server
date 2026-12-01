// Joining and leaving organizations as an account that exists (docs/api.md, "Joining, leaving, and creating
// organisations"): accepting an invitation signed in, asking to join by a verified address, leaving, being taken out,
// and making one's own. Every one of them changes the person's memberships, never the account.

import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { enc, request } from './client'
import { keys } from './hooks'
import type {
  InviteAccepted,
  JoinAnswer,
  JoinableList,
  MembershipRemovalBody,
  MembershipRemovalPlan,
  OrganizationMade,
} from './types'

export const orgApi = {
  joinable: (signal?: AbortSignal) => request<JoinableList>('/account/joinable', { signal }),
  requestJoin: (tenant: string) => request<JoinAnswer>('/join-requests', { method: 'POST', body: { tenant } }),
  withdrawJoin: (id: string) => request<void>(`/account/join-requests/${enc(id)}`, { method: 'DELETE' }),
  acceptInvite: (token: string) =>
    request<InviteAccepted>('/account/invites/accept', { method: 'POST', body: { token } }),
  createOrganization: (name: string, slug: string) =>
    request<OrganizationMade>('/tenants', { method: 'POST', body: { name, slug } }),
  // Leaving: the plan of the caller's own membership, and the leaving itself.
  leavePlan: (tenant: string, signal?: AbortSignal) =>
    request<MembershipRemovalPlan>(`/account/tenants/${enc(tenant)}/leave`, { signal }),
  leave: (tenant: string, body: MembershipRemovalBody) =>
    request<void>(`/account/tenants/${enc(tenant)}`, { method: 'DELETE', body }),
  // An administrator taking a member out.
  removalPlan: (tenant: string, user: string, signal?: AbortSignal) =>
    request<MembershipRemovalPlan>(`/admin/tenants/${enc(tenant)}/members/${enc(user)}/removal`, { signal }),
  remove: (tenant: string, user: string, body: MembershipRemovalBody) =>
    request<void>(`/admin/tenants/${enc(tenant)}/members/${enc(user)}`, { method: 'DELETE', body }),
}

const joinableKey = ['account', 'joinable'] as const

// The organizations the person may join by an address of theirs. Read each time the panel opens.
export function useJoinable(enabled = true) {
  return useQuery({
    queryKey: joinableKey,
    queryFn: ({ signal }) => orgApi.joinable(signal),
    staleTime: 0,
    enabled,
  })
}

// The memberships changed: the session lists them, and what may be joined follows from them.
function useMembershipsChanged() {
  const qc = useQueryClient()
  return () => {
    void qc.invalidateQueries({ queryKey: keys.session })
    void qc.invalidateQueries({ queryKey: joinableKey })
  }
}

export function useRequestJoin() {
  const changed = useMembershipsChanged()
  return useMutation({ mutationFn: (tenant: string) => orgApi.requestJoin(tenant), onSuccess: changed })
}

export function useWithdrawJoin() {
  const changed = useMembershipsChanged()
  return useMutation({ mutationFn: (id: string) => orgApi.withdrawJoin(id), onSuccess: changed })
}

export function useAcceptInviteAsAccount() {
  const changed = useMembershipsChanged()
  return useMutation({ mutationFn: (token: string) => orgApi.acceptInvite(token), onSuccess: changed })
}

export function useCreateOrganization() {
  const changed = useMembershipsChanged()
  return useMutation({
    mutationFn: (input: { name: string; slug: string }) => orgApi.createOrganization(input.name, input.slug),
    onSuccess: changed,
  })
}

// What leaving (kind "leave") or taking a member out (kind "remove", with the person) would do. Read fresh each time
// the dialog opens: a space may have changed hands.
export function useRemovalPlan(tenant: string, user: string | null) {
  return useQuery({
    queryKey: ['org-removal', tenant, user ?? 'me'] as const,
    queryFn: ({ signal }) => (user ? orgApi.removalPlan(tenant, user, signal) : orgApi.leavePlan(tenant, signal)),
    staleTime: 0,
    gcTime: 0,
  })
}

export function useTakeOut(tenant: string, user: string | null) {
  const changed = useMembershipsChanged()
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: MembershipRemovalBody) =>
      user ? orgApi.remove(tenant, user, body) : orgApi.leave(tenant, body),
    onSuccess: () => {
      changed()
      void qc.invalidateQueries({ queryKey: ['admin', 'members'] })
    },
  })
}
