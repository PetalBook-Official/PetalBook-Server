import { useQuery, useQueryClient } from '@tanstack/react-query'
import { api, ApiError } from '@/api/client'
import { mainClientOf } from '@/lib/tenantClient'

// The address of a space has its id after `/s/`; '' for any other path.
export function spaceOfPath(pathname: string): string {
  const m = /^\/s\/([^/]+)/.exec(pathname)
  if (!m) return ''
  try {
    return decodeURIComponent(m[1])
  } catch {
    return m[1]
  }
}

// The organization of a space that is not in the current organization's list, when the person has other places to look
// in: one request, for a space route answers for a member of the space's organization whatever organization the tab
// names. `tenant` is the organization to move the tab to (the answer's, or the one a verification step is asked by);
// nothing for a space that is not theirs, which is then not found, as one that does not exist. The answer is kept a
// little in the site's own client, which is the same for every organization, so that whoever asks next (the app, or the
// verification step that stands in its place) does not ask again.
export function useOtherTenantOfSpace(
  space: string,
  wanted: boolean,
  current: string,
  places: readonly { id: string }[],
): { pending: boolean; tenant: string | null } {
  const main = mainClientOf(useQueryClient())
  const asks = wanted && places.length > 1 && space !== ''
  const q = useQuery(
    {
      queryKey: ['spaceTenant', space],
      enabled: asks,
      staleTime: 30_000,
      gcTime: 30_000,
      retry: false,
      queryFn: async ({ signal }) => {
        try {
          return (await api.spaceTenant(space, signal)).tenant
        } catch (e) {
          // An organization that asks for a verification names itself in its answer: the step is shown there.
          const named = e instanceof ApiError && (e.body as { tenant?: unknown } | undefined)?.tenant
          if (typeof named === 'string' && named !== '') return named
          return null
        }
      },
    },
    main,
  )
  const tenant = asks && q.data && q.data !== current && places.some((p) => p.id === q.data) ? q.data : null
  return { pending: asks && q.isPending, tenant }
}
