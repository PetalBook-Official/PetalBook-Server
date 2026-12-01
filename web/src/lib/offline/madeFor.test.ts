import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { MutationObserver, QueryClient } from '@tanstack/react-query'
import { api, ApiError, currentUserId } from '@/api/client'
import { writeSettingSteps } from '@/api/admin'
import { adoptCurrentTenantId, TENANT_HEADER } from '@/lib/currentTenant'
import { forgetTenantClients, tenantClient } from '@/lib/tenantClient'
import { DEFAULT_CONFIG } from './store'
import { configure, hasCopy } from './manager'
import { ownerOf, setOfflineAllowed } from './owner'
import { pollOnce } from './poller'
import { make, network, S, type Net } from './testkit'

// A request carries the organisation it was made for, whatever the tab moved to while it was on its way: the header,
// the copy that answers it when the network is down, and what a refusal of it deletes.

let net: Net
let sent: { url: string; tenant: string | null }[] = []
// What the network does with a request instead of the fixture server: an answer, or 'down' (it cannot be reached).
let instead: ((url: string, tenant: string | null) => Response | 'down' | undefined) | undefined
beforeEach(() => {
  net = network()
  const served = globalThis.fetch
  sent = []
  instead = undefined
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.pathname + input.search : input.url
    const tenant = new Headers(init?.headers).get(TENANT_HEADER)
    sent.push({ url, tenant })
    const r = instead?.(url, tenant)
    if (r === 'down') throw new TypeError('Failed to fetch')
    if (r) return r
    // The fixture server knows neither organisation: it answers as the person's own.
    const headers = new Headers(init?.headers)
    headers.delete(TENANT_HEADER)
    return served(input, { ...init, headers })
  }) as typeof fetch
})
afterEach(() => {
  net.restore()
  setOfflineAllowed(undefined)
  adoptCurrentTenantId(null)
  forgetTenantClients()
  vi.restoreAllMocks()
})

const offlineOff = () =>
  new Response(JSON.stringify({ error: 'feature_off', feature: 'features.offline', message: 'off' }), { status: 403 })
const me = () => currentUserId()!
const A = () => ownerOf(me(), 'TENANTA')
const B = () => ownerOf(me(), 'TENANTB')

describe('the sync of one organisation’s copies while the tab is in another', () => {
  it('names the copies’ organisation on every request, and a refusal for another organisation deletes nothing', async () => {
    await make('', '甲')
    await configure(A(), 'default', DEFAULT_CONFIG)
    adoptCurrentTenantId('TENANTA')
    await pollOnce(A())
    // The tab moved to B, where offline copies are off; the poll of A's copies goes on.
    await make('', '乙')
    adoptCurrentTenantId('TENANTB')
    instead = (_url, tenant) => (tenant === 'TENANTB' ? offlineOff() : undefined)
    const from = sent.length
    await pollOnce(A())
    const made = sent.slice(from)
    expect(made.some((r) => r.url.startsWith('/api/sync/heads'))).toBe(true)
    expect(made.some((r) => r.url.startsWith('/api/spaces/default/'))).toBe(true)
    for (const r of made) expect(r.tenant, r.url).toBe('TENANTA')
    expect(hasCopy(A(), 'default')).toBe(true)
  })

  it('deletes the copies only for a refusal that answered a request made for their organisation', async () => {
    await make('', '甲')
    await configure(A(), 'default', DEFAULT_CONFIG)
    const refusal = (madeFor: string) =>
      Object.assign(
        new ApiError(403, 'feature_off', 'off', undefined, undefined, undefined, undefined, {
          feature: 'features.offline',
        }),
        { madeFor },
      )
    vi.spyOn(api, 'syncHeads').mockRejectedValueOnce(refusal('TENANTB'))
    await pollOnce(A())
    expect(hasCopy(A(), 'default')).toBe(true)
    vi.spyOn(api, 'syncHeads').mockRejectedValueOnce(refusal('TENANTA'))
    await pollOnce(A())
    expect(hasCopy(A(), 'default')).toBe(false)
  })
})

describe('an organisation’s query client', () => {
  it('has its queries and writes carry its organisation, before and after their first await', async () => {
    const client = tenantClient(new QueryClient(), me(), 'TENANTA')
    adoptCurrentTenantId('TENANTA')
    await client.fetchQuery({
      queryKey: ['now'],
      queryFn: () => {
        adoptCurrentTenantId('TENANTB')
        return api.spaces()
      },
    })
    adoptCurrentTenantId('TENANTA')
    await client.fetchQuery({
      queryKey: ['later'],
      queryFn: async ({ signal }) => {
        adoptCurrentTenantId('TENANTB')
        await Promise.resolve()
        return api.spaces(signal)
      },
    })
    adoptCurrentTenantId('TENANTA')
    await new MutationObserver(client, {
      mutationFn: () => {
        adoptCurrentTenantId('TENANTB')
        return S().createPage({ folder: '', meta: { title: '丙' }, body: '丙\n' })
      },
    }).mutate()
    const made = sent.filter((r) => r.url === '/api/spaces' || r.url.startsWith('/api/spaces/default/pages'))
    expect(made).toHaveLength(3)
    for (const r of made) expect(r.tenant, r.url).toBe('TENANTA')
  })

  it('has a write of several steps carry its organisation in every step, when the tab moves between them', async () => {
    const client = tenantClient(new QueryClient(), me(), 'TENANTA')
    adoptCurrentTenantId('TENANTA')
    // Each step is answered once the tab moved to another organisation.
    instead = (url) => {
      if (!url.startsWith('/api/admin/settings/')) return undefined
      adoptCurrentTenantId(url.endsWith('/first') ? 'TENANTB' : 'TENANTC')
      return new Response(JSON.stringify({ key: 'x' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    }
    await new MutationObserver(client, { mutationFn: writeSettingSteps }).mutate([
      { key: 'first', value: 1 },
      { key: 'second', value: 2 },
      { key: 'third', value: 3 },
    ])
    const made = sent.filter((r) => r.url.startsWith('/api/admin/settings/'))
    expect(made.map((r) => r.url)).toEqual([
      '/api/admin/settings/first',
      '/api/admin/settings/second',
      '/api/admin/settings/third',
    ])
    for (const r of made) expect(r.tenant, r.url).toBe('TENANTA')
  })
})

describe('a read the network cannot answer', () => {
  it('is answered from the copy of the organisation it was made for, not of the one the tab moved to meanwhile', async () => {
    await make('', '甲')
    await configure(B(), 'default', DEFAULT_CONFIG)
    await pollOnce(B())
    await make('', '乙')
    await configure(A(), 'default', DEFAULT_CONFIG)
    await pollOnce(A())
    // Made in A; the tab is in B by the time it fails.
    adoptCurrentTenantId('TENANTA')
    instead = (url) => {
      if (!url.startsWith('/api/spaces/default/pages')) return undefined
      adoptCurrentTenantId('TENANTB')
      return 'down'
    }
    const list = await S().listPages()
    expect(list.items.map((p) => p.title).sort()).toEqual(['乙', '甲'])
  })
})
