// An organisation's storage target (docs/api.md, "The tenant's storage target"): the GitHub organisation where its
// spaces' repositories are made, through its own installation of the site's App. One target is in use; the ones it
// had before stay, read only, while spaces are on them.
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { enc, request } from './client'
import type { StorageTargetInput, StorageTargets } from './types'

const path = (tenant: string) => `/admin/tenants/${enc(tenant)}/storage/target`

export const storageTargetApi = {
  get: (tenant: string, signal?: AbortSignal) => request<StorageTargets>(path(tenant), { signal }),
  put: (tenant: string, input: StorageTargetInput) =>
    request<StorageTargets>(path(tenant), { method: 'PUT', body: input }),
  // Checks the target in use again (once a minute for the organisation).
  check: (tenant: string) => request<StorageTargets>(`${path(tenant)}/check`, { method: 'POST' }),
  remove: (tenant: string) => request<void>(path(tenant), { method: 'DELETE' }),
}

export const storageTargetKey = (tenant: string) => ['admin', 'storage', 'target', tenant] as const

export function useStorageTarget(tenant: string, enabled = true) {
  return useQuery({
    queryKey: storageTargetKey(tenant),
    queryFn: ({ signal }) => storageTargetApi.get(tenant, signal),
    enabled: enabled && tenant !== '',
    staleTime: 5_000,
    // GitHub may have suspended the installation since: the window shows the state when the person comes back.
    refetchOnWindowFocus: true,
  })
}

// The answer of a change is the whole picture: it replaces what was read.
export function usePutStorageTarget(tenant: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (input: StorageTargetInput) => storageTargetApi.put(tenant, input),
    onSuccess: (data) => qc.setQueryData(storageTargetKey(tenant), data),
  })
}

export function useCheckStorageTarget(tenant: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: () => storageTargetApi.check(tenant),
    onSuccess: (data) => qc.setQueryData(storageTargetKey(tenant), data),
  })
}

export function useDeleteStorageTarget(tenant: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: () => storageTargetApi.remove(tenant),
    onSuccess: () => void qc.invalidateQueries({ queryKey: storageTargetKey(tenant) }),
  })
}
