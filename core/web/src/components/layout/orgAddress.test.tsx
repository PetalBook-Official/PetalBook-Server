// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { markSignedIn } from '@/api/client'
import { fixtureFetch } from '@/api/fixtures/fetch'
import { MEMBER_PERMISSIONS, MOCK_ADMIN } from '@/api/fixtures/data/people'
import { sharedSpace, type FixtureData } from '@/api/fixtures/data/model'
import { createFixtureServer, type FixtureServer } from '@/api/fixtures/server'
import type { TenantVerify } from '@/api/types'
import { t } from '@/i18n'
import { click, installDomShims, settle } from '@/testing/harness'
import { addTenant } from '@/testing/adminScene'

// The organization in the address (docs/api.md, "The current organisation"): `/o/{slug}/…` for an organization, a
// plain path for the personal home, a space's own address deciding its organization. The app is booted on the browser's
// history (jsdom's), so reloads, back and forward are the real ones.

beforeAll(installDomShims)

let host: HTMLElement | undefined
let root: Root | undefined
const realFetch = globalThis.fetch

// The next requests asking where a space is that fail (the server answers 500).
let lookupFails = 0
beforeEach(() => {
  localStorage.clear()
  lookupFails = 0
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

// The administrator is in Acme and Globex (each with a space), not in Hidden (which has one too); the personal home has
// the demo's own space. `gate` is what Globex asks of the session.
const scene =
  (gate?: TenantVerify, plain = false) =>
  (d: FixtureData) => {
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
      if (slug === 'globex' && gate) d.auth.gates = { [org.id]: gate }
    }
    const hidden = addTenant(d, 'hidden', 'Hidden')
    sharedSpace(d, 'owner', 'Hidden 档案').tenant = hidden.id
    // A person with no way into other people's spaces: an administrator would be shown the ones they manage.
    if (plain) {
      const me = d.auth.users[0]
      me.siteAdmin = false
      me.role = 'member'
      me.permissions = MEMBER_PERMISSIONS
      for (const m of Object.values(d.admin.members)) for (const x of m) if (x.userId === me.id) x.role = 'member'
    }
  }

async function boot(
  at: string | ((fx: FixtureServer) => string),
  gate?: TenantVerify,
  plain = false,
): Promise<FixtureServer> {
  const fx = createFixtureServer({ now: () => Date.now(), mode: 'accounts', data: (d) => void scene(gate, plain)(d) })
  const served = fixtureFetch(fx)
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.pathname : input.url
    if (lookupFails > 0 && /^\/api\/spaces\/[^/]+\/tenant$/.test(url)) {
      lookupFails--
      return new Response(JSON.stringify({ error: 'internal', message: 'boom' }), { status: 500 })
    }
    return served(input, init)
  }) as typeof fetch
  const login = await globalThis.fetch('/api/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ identifier: MOCK_ADMIN.username, password: MOCK_ADMIN.password }),
  })
  expect(login.status).toBe(200)
  window.history.pushState({}, '', typeof at === 'function' ? at(fx) : at)
  await start()
  return fx
}
async function start() {
  const { default: App } = await import('@/App')
  host = document.createElement('div')
  document.body.appendChild(host)
  root = createRoot(host)
  await act(async () => root!.render(<App />))
}

const text = () => document.body.textContent ?? ''
const path = () => window.location.pathname
const switcher = () => document.querySelector<HTMLElement>('[data-slot="tenant-switcher"]')
const items = () => [...document.querySelectorAll('[role="menuitemradio"]')]
// The places, once the switcher is ready for a choice (not while one is still being told to the server).
async function openPlaces() {
  await settle(() => switcher() !== null && !switcher()!.hasAttribute('disabled'), 'the switcher')
  await click(switcher())
  await settle(() => items().length >= 3, 'the places')
}
const inTab = (name: string) => () => switcher()?.textContent?.includes(name) ?? false
const spaceOf = (fx: FixtureServer, name: string) => fx.data.spaces.find((s) => s.info.name === name)!.info.id
const tenantOf = (fx: FixtureServer, slug: string) => fx.data.admin.tenants.find((x) => x.slug === slug)!.id
const go = (what: 'back' | 'forward') =>
  act(async () => {
    window.history[what]()
    await new Promise((r) => setTimeout(r, 60))
  })
const SSO: TenantVerify = {
  code: 'tenant_sso_required',
  methods: ['sso'],
  start: '/api/auth/oidc/globex-sso/start',
  provider: 'Globex ID',
}

describe('an address that names an organization', () => {
  it('puts the tab in that organization, whatever the server remembers, and keeps it in every address after', async () => {
    const fx = await boot('/o/globex/')
    await settle(() => text().includes('Globex 公告'), "Globex's space")
    expect(switcher()!.textContent).toContain('Globex')
    expect(text()).not.toContain('Acme 手册')
    // The router lands on the last space, and the address still names the organization.
    await settle(() => path().startsWith('/o/globex/s/'), 'the space, in the organization')
    for (const r of fx.requests.filter((x) => x.method === 'GET' && x.url === '/api/spaces'))
      expect(r.tenant).toBe(tenantOf(fx, 'globex'))
  })

  it('is the ordinary not-found page for an organization that is not theirs, whether or not it exists', async () => {
    let seen: string[] = []
    for (const slug of ['hidden', 'nowhere']) {
      const fx = await boot(`/o/${slug}/`)
      await settle(() => text().includes(t.notFound), `not found for ${slug}`)
      expect(text()).not.toContain('Hidden')
      expect(text()).not.toContain('Hidden 档案')
      // The address is left as it was given, and nothing was asked of the organization.
      expect(path()).toBe(`/o/${slug}/`)
      expect(fx.requests.some((r) => r.tenant !== null && r.tenant === tenantOf(fx, 'hidden'))).toBe(false)
      // (Only the page itself: the frame around it, the switcher and the sidebar, fills in at its own pace.)
      seen = [...seen, document.querySelector('main')?.textContent ?? '']
      await act(async () => root!.unmount())
      root = undefined
      host?.remove()
      vi.resetModules()
    }
    // The page says the same for both: nothing tells the one that exists from the one that does not.
    expect(seen[0]).toContain(t.notFound)
    expect(seen[0].replace('hidden', '')).toBe(seen[1].replace('nowhere', ''))
  })

  it('is written onto a plain address: the first one of the tab takes the organization the server remembers', async () => {
    await boot('/settings/profile')
    // The administrator's first organization (Acme) is the server's default for a plain link.
    await settle(() => path().startsWith('/o/acme/settings'), 'the plain link written with its organization')
  })

  it('goes with a reload: the same address opens in the same organization', async () => {
    await boot('/o/globex/')
    await settle(() => path().startsWith('/o/globex/s/'), 'the space')
    const here = path()
    await act(async () => root!.unmount())
    root = undefined
    host?.remove()
    vi.resetModules()
    const fx = createFixtureServer({ now: () => Date.now(), mode: 'accounts', data: (d) => void scene()(d) })
    globalThis.fetch = fixtureFetch(fx)
    await globalThis.fetch('/api/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ identifier: MOCK_ADMIN.username, password: MOCK_ADMIN.password }),
    })
    expect(path()).toBe(here)
    await start()
    await settle(() => text().includes('Globex 公告') || text().includes('Globex'), 'Globex')
    expect(switcher()!.textContent).toContain('Globex')
  })
})

describe('switching in the switcher', () => {
  it("goes to the organization's address, the personal home's is a plain one, and back and forward keep each", async () => {
    const fx = await boot('/o/acme/')
    await settle(() => text().includes('Acme 手册') && path().startsWith('/o/acme/s/'), 'Acme')
    const acmeAt = path()
    await openPlaces()
    await click(items().findLast((e) => e.textContent?.includes('Globex')))
    await settle(() => text().includes('Globex 公告') && path().startsWith('/o/globex/s/'), 'Globex')
    const globexAt = path()
    await openPlaces()
    await click(items().findLast((e) => e.textContent?.includes(t.tenantSwitcher.home)))
    await settle(() => switcher()!.textContent!.includes(t.tenantSwitcher.home), 'the home')
    await settle(() => text().includes(fx.data.spaces[0].info.name), 'the personal space')
    expect(path()).toMatch(/^\/s\//)

    // Back: Globex's address, in Globex; back again: Acme's, in Acme; forward: Globex again.
    await go('back')
    await settle(() => path() === globexAt && text().includes('Globex 公告'), 'back to Globex')
    expect(switcher()!.textContent).toContain('Globex')
    await go('back')
    await settle(() => path() === acmeAt && text().includes('Acme 手册'), 'back to Acme')
    expect(switcher()!.textContent).toContain('Acme')
    expect(text()).not.toContain('Globex 公告')
    await go('forward')
    await settle(() => path() === globexAt && text().includes('Globex 公告'), 'forward to Globex')
    // What was asked in each place named it.
    const spaces = fx.requests.filter((r) => r.method === 'GET' && r.url === '/api/spaces')
    expect(new Set(spaces.map((r) => r.tenant))).toEqual(
      new Set([tenantOf(fx, 'acme'), tenantOf(fx, 'globex'), '0000000000']),
    )
  })
})

describe('a link to a space', () => {
  it('of another organization of theirs opens it there, asking once where it is, and the address says where', async () => {
    // The server's default is Acme; the link is to a space of Globex.
    const fx = await boot((f) => `/s/${spaceOf(f, 'Globex 公告')}`)
    await settle(inTab('Globex'), 'the tab in Globex')
    await settle(() => path().startsWith('/o/globex/s/'), 'the address names the organization')
    await settle(() => text().includes('Globex 公告'), "Globex's space")
    expect(text()).not.toContain(t.editor.spaceMissing)
    // One question about the space's organization; none to the organizations that may not hold it.
    const asked = fx.requests.filter((r) => r.url.endsWith('/tenant'))
    expect(asked).toHaveLength(1)
    expect(asked[0].url).toBe(`/api/spaces/${spaceOf(fx, 'Globex 公告')}/tenant`)
  })

  it('of the personal home opens it at home', async () => {
    const fx = await boot('/o/acme/')
    await settle(() => text().includes('Acme 手册'), 'Acme')
    const home = fx.data.spaces[0].info
    await act(async () => {
      window.history.pushState({}, '', `/s/${home.id}`)
      window.dispatchEvent(new PopStateEvent('popstate'))
    })
    await settle(inTab(t.tenantSwitcher.home), 'the home')
    expect(path()).toBe(`/s/${home.id}`)
  })

  it('of an organization they are not in is not found, as one that does not exist is', async () => {
    const fx = await boot((f) => `/s/${spaceOf(f, 'Hidden 档案')}`, undefined, true)
    await settle(() => text().includes(t.editor.spaceMissing), 'not found')
    expect(text()).not.toContain('Hidden')
    expect(switcher()!.textContent).toContain('Acme')
    expect(fx.requests.filter((r) => r.url.endsWith('/tenant'))).toHaveLength(1)
  })

  it('of an organization that asks for a verification shows that step first, and comes back to the link', async () => {
    const fx = await boot((f) => `/s/${spaceOf(f, 'Globex 公告')}`, SSO)
    await settle(() => text().includes(t.tenantVerify.ssoTitle('Globex')), 'the verification step')
    expect(text()).not.toContain('Globex 公告')
    const here = path()
    expect(here).toBe(`/o/globex/s/${spaceOf(fx, 'Globex 公告')}`)
    // The way on returns to this address, organization and all.
    const went: string[] = []
    const { leave } = await import('./TenantVerify')
    leave.to = (url) => void went.push(url)
    const go = [...document.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === t.tenantVerify.continueWith('Globex ID'),
    )
    await click(go)
    await settle(() => went.length === 1, 'leaving for the provider')
    const start = fx.requests.find((r) => r.method === 'POST' && r.url === '/api/auth/oidc/globex-sso/start')
    expect(start && JSON.parse(start.body ?? '{}')).toMatchObject({ intent: 'verify', return: here })
  })

  it('in the organization the tab is in asks nothing', async () => {
    const fx = await boot((f) => `/s/${spaceOf(f, 'Acme 手册')}`)
    await settle(() => text().includes('Acme 手册'), 'the space')
    expect(fx.requests.some((r) => r.url.endsWith('/tenant'))).toBe(false)
  })
})

describe('a space address that names another place of theirs than the one the space is in', () => {
  // The address is written again for the place the space is in, in place: no entry is added to the history.
  it('of an organization: the address is written with the organization the space is in', async () => {
    const at = (f: FixtureServer) => `/o/acme/s/${spaceOf(f, 'Globex 公告')}`
    const fx = await boot(at, undefined, true)
    const entries = window.history.length
    const id = spaceOf(fx, 'Globex 公告')
    await settle(() => path() === `/o/globex/s/${id}`, "the address names the space's organization")
    await settle(() => text().includes('Globex 公告'), "Globex's space")
    expect(switcher()!.textContent).toContain('Globex')
    expect(window.history.length).toBe(entries)
    expect(fx.requests.filter((r) => r.url.endsWith('/tenant'))).toHaveLength(1)
  })

  it('of the personal home: the address is the plain one', async () => {
    const fx = await boot((f) => `/o/acme/s/${f.data.spaces[0].info.id}`, undefined, true)
    const entries = window.history.length
    const home = fx.data.spaces[0].info
    await settle(() => path() === `/s/${home.id}`, 'the plain address')
    await settle(inTab(t.tenantSwitcher.home), 'the home')
    await settle(() => text().includes(home.name), 'the personal space')
    expect(window.history.length).toBe(entries)
  })

  it('that is plain, for a space of an organization, while the tab is at home', async () => {
    const fx = await boot('/o/acme/', undefined, true)
    await settle(() => text().includes('Acme 手册'), 'Acme')
    await openPlaces()
    await click(items().findLast((e) => e.textContent?.includes(t.tenantSwitcher.home)))
    await settle(() => switcher()!.textContent!.includes(t.tenantSwitcher.home), 'the home')
    const id = spaceOf(fx, 'Globex 公告')
    await act(async () => {
      window.history.pushState({}, '', `/s/${id}`)
      window.dispatchEvent(new PopStateEvent('popstate'))
    })
    const entries = window.history.length
    await settle(() => path() === `/o/globex/s/${id}`, 'the address names the organization')
    await settle(() => text().includes('Globex 公告'), "Globex's space")
    expect(window.history.length).toBe(entries)
  })

  it('of an organization that asks for a verification, for a space of another: the space, and no step', async () => {
    const fx = await boot((f) => `/o/globex/s/${spaceOf(f, 'Acme 手册')}`, SSO, true)
    const id = spaceOf(fx, 'Acme 手册')
    await settle(() => path() === `/o/acme/s/${id}`, "the address names the space's organization")
    await settle(() => text().includes('Acme 手册'), "Acme's space")
    expect(text()).not.toContain(t.tenantVerify.ssoTitle('Globex'))
  })

  it('of a space the person cannot reach anywhere: not found', async () => {
    await boot((f) => `/o/acme/s/${spaceOf(f, 'Hidden 档案')}`, undefined, true)
    await settle(() => text().includes(t.editor.spaceMissing), 'not found')
    expect(text()).not.toContain('Hidden 档案')
  })

  it('when asking where the space is fails: an error with a way to ask again, which then opens it', async () => {
    lookupFails = 1
    const fx = await boot((f) => `/o/acme/s/${spaceOf(f, 'Globex 公告')}`, undefined, true)
    const retry = () => [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === t.list.retry)
    await settle(() => retry() !== undefined, 'the error, with a retry')
    expect(text()).not.toContain(t.editor.spaceMissing)
    await click(retry())
    const id = spaceOf(fx, 'Globex 公告')
    await settle(() => path() === `/o/globex/s/${id}` && text().includes('Globex 公告'), "Globex's space")
  })

  it('of an organization that asks for a verification, when asking where the space is fails: the error, not the step', async () => {
    lookupFails = 1
    const fx = await boot((f) => `/o/globex/s/${spaceOf(f, 'Acme 手册')}`, SSO, true)
    const retry = () => [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === t.list.retry)
    await settle(() => retry() !== undefined, 'the error, with a retry')
    // The person is not asked to verify for an organization the space may not be in.
    expect(text()).not.toContain(t.tenantVerify.ssoTitle('Globex'))
    await click(retry())
    const id = spaceOf(fx, 'Acme 手册')
    await settle(() => path() === `/o/acme/s/${id}` && text().includes('Acme 手册'), "Acme's space")
    expect(text()).not.toContain(t.tenantVerify.ssoTitle('Globex'))
  })
})
