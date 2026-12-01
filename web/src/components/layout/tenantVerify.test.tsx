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
import { t } from '@/i18n'
import { ts } from '@/i18n/signin'
import { click, installDomShims, settle } from '@/testing/harness'
import { addTenant } from '@/testing/adminScene'
import { PlaceList } from './TenantSwitcher'

// An organization that asks more of the session than it has proved (docs/api.md, "Security rules per
// organisation"): the switcher marks it with a lock, choosing it opens the verification step, and a request the
// organization refuses shows that step, never an error page or the sign-in page.

beforeAll(installDomShims)

let host: HTMLElement | undefined
let root: Root | undefined
const realFetch = globalThis.fetch
const realCredentials = Object.getOwnPropertyDescriptor(navigator, 'credentials')

beforeEach(() => {
  localStorage.clear()
})
afterEach(async () => {
  if (root) await act(async () => root!.unmount())
  host?.remove()
  document.body.innerHTML = ''
  globalThis.fetch = realFetch
  if (realCredentials) Object.defineProperty(navigator, 'credentials', realCredentials)
  else delete (navigator as { credentials?: unknown }).credentials
  delete (globalThis as { PublicKeyCredential?: unknown }).PublicKeyCredential
  markSignedIn()
  root = host = undefined
  vi.resetModules()
})

// The modules are loaded afresh for each test (the app keeps who is signed in, and where, in them): what a test asks
// of them is asked of the ones the app under test runs on.
const signedOut = async () => (await import('@/api/client')).isSignedOut()

async function boot(
  scene: (d: FixtureData) => void,
  at = '/',
  signedIn?: (d: FixtureData) => void,
): Promise<FixtureServer> {
  const fx = createFixtureServer({ now: () => Date.now(), mode: 'accounts', data: (d) => void scene(d) })
  globalThis.fetch = fixtureFetch(fx)
  const login = await globalThis.fetch('/api/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ identifier: MOCK_ADMIN.username, password: MOCK_ADMIN.password }),
  })
  expect(login.status).toBe(200)
  signedIn?.(fx.data)
  window.history.pushState({}, '', at)
  const { default: App } = await import('@/App')
  host = document.createElement('div')
  document.body.appendChild(host)
  root = createRoot(host)
  await act(async () => root!.render(<App />))
  return fx
}

const text = () => document.body.textContent ?? ''
const switcher = () => document.querySelector<HTMLElement>('[data-slot="tenant-switcher"]')
const button = (label: string) =>
  [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === label) ?? null
const items = () => [...document.querySelectorAll('[role="menuitemradio"]')]

const SSO: TenantVerify = {
  code: 'tenant_sso_required',
  methods: ['sso'],
  start: '/api/auth/oidc/globex-sso/start',
  provider: 'Globex ID',
}
const PASSKEY: TenantVerify = { code: 'passkey_required', methods: ['passkey'] }

// The administrator is in Acme, which asks nothing, and in Globex, which asks what `verify` says.
const scene = (verify: TenantVerify) => (d: FixtureData) => {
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
    if (slug === 'globex') d.auth.gates = { [org.id]: verify }
  }
}
const globexOf = (fx: FixtureServer) => fx.data.admin.tenants.find((x) => x.slug === 'globex')!

async function openPlaces() {
  await settle(() => switcher() !== null, 'the switcher')
  await click(switcher())
  await settle(() => items().length === 3, 'the places')
  return items().find((e) => e.textContent?.includes('Globex'))!
}

describe('an organization that needs verification', () => {
  it('has a lock in the switcher, and choosing it asks before anything of it is read', async () => {
    const fx = await boot(scene(SSO))
    const row = await openPlaces()
    expect(row.querySelector('[data-slot="place-lock"]')).not.toBeNull()
    expect(row.textContent).toContain(t.tenantSwitcher.locked)
    expect(
      items()
        .find((e) => e.textContent?.includes('Acme'))!
        .querySelector('[data-slot="place-lock"]'),
    ).toBeNull()
    const before = fx.requests.length
    await click(row)
    await settle(() => text().includes(t.tenantVerify.ssoTitle('Globex')), 'the verification step')
    expect(text()).toContain(t.tenantVerify.unaffected)
    // The step is a dialog over the organization they were in: nothing was switched, nothing of Globex was asked.
    expect(switcher()!.textContent).toContain('Acme')
    expect(fx.requests.slice(before).some((r) => r.tenant === globexOf(fx).id)).toBe(false)
    // Cancel is on the left, the way on is on the right.
    const actions = [...document.querySelectorAll('[data-slot="dialog-footer"] button')].map((b) => b.textContent)
    expect(actions).toEqual([t.tenantVerify.cancel, t.tenantVerify.continueWith('Globex ID')])
    await click(button(t.tenantVerify.cancel))
    await settle(() => !text().includes(t.tenantVerify.ssoTitle('Globex')), 'the dialog closing')
    expect(switcher()!.textContent).toContain('Acme')
  })

  it('puts three ways one under another (two stay side by side), the way on first and Cancel last', async () => {
    ;(globalThis as { PublicKeyCredential?: unknown }).PublicKeyCredential = function () {}
    await boot(scene({ ...SSO, methods: ['sso', 'passkey'] }))
    await click(await openPlaces())
    await settle(() => button(t.tenantVerify.usePasskey) !== null, 'the ways')
    const footer = document.querySelector('[data-slot="dialog-footer"]')!
    // A column on every width: three buttons do not fit in a row of a dialog this wide.
    expect(footer.className).toContain('sm:flex-col-reverse')
    expect([...footer.querySelectorAll('button')].map((b) => b.textContent)).toEqual([
      t.tenantVerify.cancel,
      t.tenantVerify.usePasskey,
      t.tenantVerify.continueWith('Globex ID'),
    ])
    await click(button(t.tenantVerify.cancel))
    await settle(() => document.querySelector('[data-slot="dialog-footer"]') === null, 'the dialog closing')
  })

  it('goes to its single sign-on for this session, and comes back into the organization', async () => {
    const fx = await boot(scene(SSO))
    const went: string[] = []
    const { leave } = await import('./TenantVerify')
    leave.to = (url) => void went.push(url)
    await click(await openPlaces())
    await settle(() => button(t.tenantVerify.continueWith('Globex ID')) !== null, 'the button')
    await click(button(t.tenantVerify.continueWith('Globex ID')))
    await settle(() => went.length === 1, 'leaving for the provider')
    const globex = globexOf(fx)
    const start = fx.requests.find((r) => r.method === 'POST' && r.url === '/api/auth/oidc/globex-sso/start')
    expect(start && JSON.parse(start.body ?? '{}')).toEqual({
      intent: 'verify',
      tenant: globex.id,
      return: '/o/globex/',
    })
    // The server was told where the session is going, so the way back lands there.
    expect(fx.data.auth.currentTenant).toBe(globex.id)
    expect(fx.data.auth.signedIn).not.toBeNull()
  })

  it('takes a passkey in the same session, then lands in the organization', async () => {
    const fx = await boot(scene({ ...PASSKEY, code: 'session_expired_for_tenant' }))
    ;(globalThis as { PublicKeyCredential?: unknown }).PublicKeyCredential = function () {}
    const raw = new Uint8Array([1, 2, 3]).buffer
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: {
        get: async () => ({
          id: 'AQID',
          rawId: raw,
          type: 'public-key',
          response: { clientDataJSON: raw, authenticatorData: raw, signature: raw, userHandle: null },
          getClientExtensionResults: () => ({}),
        }),
      },
    })
    await click(await openPlaces())
    await settle(() => text().includes(t.tenantVerify.expiredTitle('Globex')), 'the verification step')
    await click(button(t.tenantVerify.usePasskey))
    await settle(() => text().includes('Globex 公告'), "Globex's space")
    expect(switcher()!.textContent).toContain('Globex')
    expect(text()).not.toContain('Acme 手册')
    const globex = globexOf(fx)
    const begin = fx.requests.find((r) => r.url === '/api/session/verify/passkey/begin')
    expect(begin && JSON.parse(begin.body ?? '{}')).toEqual({ tenant: globex.id })
    expect(fx.requests.some((r) => r.url.startsWith('/api/session/verify/passkey/finish?ceremony='))).toBe(true)
    expect(fx.data.auth.gates?.[globex.id]).toBeUndefined()
  })

  it('shows the step in place of the pages when the organization they are in asks, and keeps them signed in', async () => {
    // Globex is where the session is, and its proof has ended: every request there answers 401 with its code.
    const fx = await boot(
      scene({ code: 'session_expired_for_tenant', methods: ['sso'], start: SSO.start, provider: SSO.provider }),
      '/',
      (d) => void (d.auth.currentTenant = d.admin.tenants.find((x) => x.slug === 'globex')!.id),
    )
    await settle(() => text().includes(t.tenantVerify.expiredTitle('Globex')), 'the verification step')
    expect(text()).not.toContain('Globex 公告')
    expect(await signedOut()).toBe(false)
    expect(fx.data.auth.signedIn).not.toBeNull()
    expect(button(t.tenantVerify.continueWith('Globex ID'))).not.toBeNull()
    // The way out is the personal home, which asks nothing.
    await click(button(t.tenantVerify.goHome))
    await settle(() => text().includes(fx.data.spaces[0].info.name), 'the personal space')
    expect(text()).not.toContain(t.tenantVerify.expiredTitle('Globex'))
    expect(await signedOut()).toBe(false)
  })

  it('shows the step when a request is refused after the page was read', async () => {
    const fx = await boot(scene(SSO))
    await settle(() => text().includes('Acme 手册'), "Acme's space")
    // Acme turns its rule on while the page is open: the next request there is refused with the organization named.
    const acme = fx.data.admin.tenants.find((x) => x.slug === 'acme')!
    fx.data.auth.gates = { ...fx.data.auth.gates, [acme.id]: { ...PASSKEY } }
    const { api } = await import('@/api/client')
    await act(async () => {
      await api.spaces().catch(() => undefined)
    })
    await settle(() => text().includes(t.tenantVerify.passkeyTitle('Acme')), 'the verification step')
    expect(await signedOut()).toBe(false)
    // A refusal for a passkey that names an organization is not the hold of a session without one.
    expect(text()).not.toContain(ts.held.title)
  })

  it('says why a verification that came back failed', async () => {
    await boot(scene(SSO), '/?verify_error=different_account')
    await settle(() => text().includes(t.tenantVerify.errors.different_account), 'the reason')
    expect(window.location.search).toBe('')
  })
})

describe('the sheet of places with a locked one', () => {
  it('marks it and still names it when picked', async () => {
    host = document.createElement('div')
    document.body.appendChild(host)
    root = createRoot(host)
    const onPick = vi.fn()
    const places = [
      { id: '0000000000', slug: '', name: 'Personal', home: true },
      { id: 'T1', slug: 'globex', name: 'Globex', home: false, verify: SSO },
    ]
    await act(async () => root!.render(<PlaceList places={places} current="0000000000" onPick={onPick} />))
    const row = document.querySelectorAll('[role="option"]')[1]
    expect(row.querySelector('[data-slot="place-lock"]')).not.toBeNull()
    expect(row.textContent).toContain(t.tenantSwitcher.locked)
    await click(row.querySelector('button'))
    expect(onPick).toHaveBeenCalledWith('T1')
  })
})
