import { MutationCache, QueryCache, QueryClient } from '@tanstack/react-query'
import { refreshFeaturesOnRefusal } from './features'

// One QueryClient for each organisation the person acts in (docs/api.md, "The current organisation"): what the app has
// read in one organisation is never shown in another, whatever the tab does in between, because the cache it is in
// belongs to the organisation, as the console's belongs to its scope (lib/scopedClient). Switching organisations swaps
// the client under the app; going back finds what the first visit read (and reads it again, as any returning page).
//
// The session is the exception: it is the person's, one for the tab, kept by the site's own client (`main`). Reading it
// goes there (mainClientOf), and so do the writes and refreshes a component makes through the organisation's client
// (signing out, a new passkey, a changed name), so nothing about who is signed in lives in two places.

const mainOf = new WeakMap<QueryClient, QueryClient>()

// The client that holds the session for qc: the site's client when qc is an organisation's, else qc itself.
export const mainClientOf = (qc: QueryClient): QueryClient => mainOf.get(qc) ?? qc

const isSession = (key: readonly unknown[] | undefined) => key?.[0] === 'session'

let owner: { main: QueryClient; who: string | null } | null = null
const made = new Map<string, QueryClient>()
// The client the app is under now, for what is not a component (the handlers of the API client's events).
let active: QueryClient | null = null

export const activeTenantClient = (): QueryClient | null => active

// The QueryClient of tenant's cache for the site's client `main`: the same one while the same person looks at the same
// tenant. A different person starts over.
export function tenantClient(main: QueryClient, who: string | null, tenant: string): QueryClient {
  if (!owner || owner.main !== main || owner.who !== who) {
    made.clear()
    owner = { main, who }
  }
  const prev = made.get(tenant)
  if (prev) {
    active = prev
    return prev
  }
  const client = new QueryClient({
    defaultOptions: main.getDefaultOptions(),
    // A feature switched off while the page is open is noticed from a refusal, as in the site's client.
    queryCache: new QueryCache({ onError: (e) => refreshFeaturesOnRefusal(client, e) }),
    mutationCache: new MutationCache({ onError: (e) => refreshFeaturesOnRefusal(client, e) }),
  })
  mainOf.set(client, main)

  const getQueryData = client.getQueryData.bind(client)
  client.getQueryData = ((key: readonly unknown[], ...rest: unknown[]) =>
    isSession(key)
      ? (main.getQueryData as (...a: unknown[]) => unknown)(key, ...rest)
      : (getQueryData as (...a: unknown[]) => unknown)(key, ...rest)) as typeof client.getQueryData
  const setQueryData = client.setQueryData.bind(client)
  client.setQueryData = ((key: readonly unknown[], ...rest: unknown[]) =>
    isSession(key)
      ? (main.setQueryData as (...a: unknown[]) => unknown)(key, ...rest)
      : (setQueryData as (...a: unknown[]) => unknown)(key, ...rest)) as typeof client.setQueryData
  const invalidate = client.invalidateQueries.bind(client)
  client.invalidateQueries = ((filters?: { queryKey?: readonly unknown[] }, ...rest: unknown[]) =>
    isSession(filters?.queryKey)
      ? (main.invalidateQueries as (...a: unknown[]) => unknown)(filters, ...rest)
      : (invalidate as (...a: unknown[]) => unknown)(filters, ...rest)) as typeof client.invalidateQueries

  made.set(tenant, client)
  active = client
  return client
}

// The person signed out (or another signed in): every organisation's cache is dropped.
export function forgetTenantClients(): void {
  made.clear()
  owner = null
  active = null
}
