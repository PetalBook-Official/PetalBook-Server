// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { markSignedIn } from '@/api/client'
import { fixtureFetch } from '@/api/fixtures/fetch'
import { MOCK_ADMIN } from '@/api/fixtures/data/people'
import { sharedSpace, type FixtureData } from '@/api/fixtures/data/model'
import { createFixtureServer, type FixtureServer } from '@/api/fixtures/server'
import type { TenantVerify } from '@/api/types'
import { DEFAULT_CONFIG, configure, hasCopy, ownerOf } from '@/lib/offline'
import { freshDevice } from '@/lib/offline/testkit'
import { ownersOf } from '@/lib/offline/registry'
import { click, installDomShims, settle } from '@/testing/harness'
import { addTenant } from '@/testing/adminScene'

// The copies on the device are kept per organization (docs/design/3-7.md, "As built in PR 10"): the app syncs the
// organization the tab is in, switching wipes nothing, and an organization that is left, or asks for a verification, or
// a session that stores nothing, keeps no copy.

beforeAll(installDomShims)

let host: HTMLElement | undefined
let root: Root | undefined
const realFetch = globalThis.fetch

beforeEach(() => {
  freshDevice()
})
afterEach(async () => {
  if (root) await act(async () => root!.unmount())
  host?.remove()
  document.body.innerHTML = ''
  globalThis.fetch = realFetch
  markSignedIn()
  root = host = undefined
  vi.resetModules()
})

const SSO: TenantVerify = { code: 'tenant_sso_required', methods: ['sso'], start: '/api/auth/oidc/globex-sso/start' }

interface Ids {
  user: string
  acme: string
  globex: string
  spaceA: string
  spaceG: string
  home: string
}

// The administrator is in Acme and Globex (which asks `gate` of the session), each with a space; copies of the spaces
// are on the device for the home, Acme, Globex, an organization they are no longer in, and from before copies were
// kept per organization.
async function boot(
  at: string,
  opts: { gate?: TenantVerify; scoped?: boolean } = {},
): Promise<{ fx: FixtureServer; ids: Ids }> {
  const fx = createFixtureServer({
    now: () => Date.now(),
    mode: 'accounts',
    data: (d: FixtureData) => {
      for (const [slug, name, space] of [
        ['acme', 'Acme', 'Acme 手册'],
        ['globex', 'Globex', 'Globex 公告'],
      ] as const) {
        const org = addTenant(d, slug, name)
        d.admin.members[org.id] = [
          {
            userId: d.auth.users[0].id,
            role: 'admin',
            via: 'created',
            state: 'active',
            emergency: false,
            joined: '2026-11-01T09:00:00Z',
          },
        ]
        sharedSpace(d, 'owner', space).tenant = org.id
        if (slug === 'globex' && opts.gate) d.auth.gates = { [org.id]: opts.gate }
      }
    },
  })
  const id = (name: string) => fx.data.spaces.find((s) => s.info.name === name)!.info.id
  const ids: Ids = {
    user: fx.data.auth.users[0].id,
    acme: fx.data.admin.tenants.find((x) => x.slug === 'acme')!.id,
    globex: fx.data.admin.tenants.find((x) => x.slug === 'globex')!.id,
    spaceA: id('Acme 手册'),
    spaceG: id('Globex 公告'),
    home: fx.data.spaces[0].info.id,
  }
  if (opts.scoped) fx.data.auth.scoped = ids.acme
  globalThis.fetch = fixtureFetch(fx)
  await globalThis.fetch('/api/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ identifier: MOCK_ADMIN.username, password: MOCK_ADMIN.password }),
  })
  for (const [tenant, space] of [
    [ids.acme, ids.spaceA],
    [ids.globex, ids.spaceG],
    ['01TNLOST', 'LOSTSPACE'],
    ['0000000000', ids.home],
  ] as const)
    await configure(ownerOf(ids.user, tenant), space, DEFAULT_CONFIG)
  await configure(ids.user, 'OLDSPACE', DEFAULT_CONFIG)
  window.history.pushState({}, '', at)
  const { default: App } = await import('@/App')
  host = document.createElement('div')
  document.body.appendChild(host)
  root = createRoot(host)
  await act(async () => root!.render(<App />))
  return { fx, ids }
}

const heads = (fx: FixtureServer) => fx.requests.filter((r) => r.url.startsWith('/api/sync/heads'))
const switcher = () => document.querySelector<HTMLElement>('[data-slot="tenant-switcher"]')

describe('the copies of an account, by organization', () => {
  it('syncs the organization the tab is in and nothing of the others, and keeps theirs when the tab goes elsewhere', async () => {
    const { fx, ids } = await boot('/o/acme/')
    await settle(() => heads(fx).length > 0, 'a poll')
    // Only Acme's space is asked about.
    for (const r of heads(fx)) expect(r.url).toBe(`/api/sync/heads?space=${ids.spaceA}`)
    // Nothing is shown from another organization, and nothing of theirs was deleted for the tab leaving them.
    expect(hasCopy(ownerOf(ids.user, ids.globex), ids.spaceG)).toBe(true)
    await click(switcher())
    await settle(() => document.querySelectorAll('[role="menuitemradio"]').length === 3, 'the places')
    const before = heads(fx).length
    await click([...document.querySelectorAll('[role="menuitemradio"]')].find((e) => e.textContent?.includes('Globex')))
    await settle(() => heads(fx).length > before, 'a poll in Globex')
    expect(heads(fx).at(-1)!.url).toBe(`/api/sync/heads?space=${ids.spaceG}`)
    expect(hasCopy(ownerOf(ids.user, ids.acme), ids.spaceA)).toBe(true)
  })

  it('deletes the copies of an organization that is not theirs any more, and those made before copies were per organization', async () => {
    const { ids } = await boot('/o/acme/')
    await settle(() => !hasCopy(ownerOf(ids.user, '01TNLOST'), 'LOSTSPACE'), 'the organization they left')
    await settle(() => !hasCopy(ids.user, 'OLDSPACE'), 'the copy of no organization')
    expect(ownersOf(ids.user).sort()).toEqual(
      [ownerOf(ids.user, ids.acme), ownerOf(ids.user, ids.globex), ownerOf(ids.user, '0000000000')].sort(),
    )
  })

  it('deletes the copies of an organization that asks for a verification, and syncs nothing of it', async () => {
    const { fx, ids } = await boot('/o/acme/', { gate: SSO })
    await settle(() => !hasCopy(ownerOf(ids.user, ids.globex), ids.spaceG), 'the organization that asks')
    expect(hasCopy(ownerOf(ids.user, ids.acme), ids.spaceA)).toBe(true)
    await settle(() => heads(fx).length > 0, 'a poll')
    for (const r of heads(fx)) expect(r.url).not.toContain(ids.spaceG)
  })

  it('stores nothing in a session for one organization only, and deletes nothing either', async () => {
    const { fx, ids } = await boot('/o/acme/', { scoped: true })
    await act(async () => void (await new Promise((r) => setTimeout(r, 300))))
    expect(heads(fx)).toEqual([])
    expect(hasCopy(ownerOf(ids.user, ids.acme), ids.spaceA)).toBe(true)
    expect(hasCopy(ownerOf(ids.user, '0000000000'), ids.home)).toBe(true)
  })
})
