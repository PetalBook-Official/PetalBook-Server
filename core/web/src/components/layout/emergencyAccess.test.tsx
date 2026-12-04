// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { markSignedIn } from '@/api/client'
import { fixtureFetch } from '@/api/fixtures/fetch'
import { MOCK_ADMIN } from '@/api/fixtures/data/people'
import { sharedSpace, type FixtureData } from '@/api/fixtures/data/model'
import { createFixtureServer, type FixtureServer } from '@/api/fixtures/server'
import { t } from '@/i18n'
import { tc } from '@/i18n/console'
import { click, installDomShims, settle } from '@/testing/harness'
import { addTenant } from '@/testing/adminScene'

// Emergency access (docs/api.md, "Emergency accounts"): an emergency account of an organization that requires its
// single sign-on is offered a way in of its own, apart from the verification, that says what it is; taking it opens the
// organization's administration only, under a bar that says until when.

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

// Globex requires its single sign-on, and the person is one of its emergency accounts; they administer it, and nothing of
// the site.
const scene = (d: FixtureData) => {
  const me = d.auth.users[0]
  me.siteAdmin = false
  me.permissions = (me.permissions ?? []).filter((k) => !k.startsWith('site.'))
  for (const [slug, name, space] of [
    ['acme', 'Acme', 'Acme 手册'],
    ['globex', 'Globex', 'Globex 公告'],
  ] as const) {
    const org = addTenant(d, slug, name)
    d.admin.members[org.id] = [
      {
        userId: me.id,
        role: 'admin',
        via: 'created',
        state: 'active',
        emergency: true,
        joined: '2026-11-01T09:00:00Z',
      },
    ]
    sharedSpace(d, 'owner', space).tenant = org.id
    if (slug === 'globex')
      d.auth.gates = {
        [org.id]: {
          code: 'tenant_sso_required',
          methods: ['sso'],
          start: '/api/auth/oidc/globex-sso/start',
          provider: 'Globex ID',
          emergency: true,
        },
      }
  }
}

async function boot(more?: (d: FixtureData) => void): Promise<FixtureServer> {
  const fx = createFixtureServer({
    now: () => Date.now(),
    mode: 'accounts',
    data: (d) => {
      scene(d)
      more?.(d)
    },
  })
  globalThis.fetch = fixtureFetch(fx)
  const login = await globalThis.fetch('/api/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ identifier: MOCK_ADMIN.username, password: MOCK_ADMIN.password }),
  })
  expect(login.status).toBe(200)
  window.history.pushState({}, '', '/')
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

function withPasskey() {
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
}

async function chooseGlobex() {
  await settle(() => switcher() !== null, 'the switcher')
  await click(switcher())
  await settle(() => items().length === 3, 'the places')
  await click(items().find((e) => e.textContent?.includes('Globex')))
  await settle(() => text().includes(t.tenantVerify.ssoTitle('Globex')), 'the verification step')
}

describe('emergency access', () => {
  it('tells an emergency account signed in without its password to sign in again with it', async () => {
    await boot((d) => {
      for (const g of Object.values(d.auth.gates ?? {})) {
        delete g.emergency
        g.emergencyPassword = true
      }
    })
    await chooseGlobex()
    const note = document.querySelector('[data-slot="emergency-password"]')
    expect(note).not.toBeNull()
    expect(note!.textContent).toBe(t.tenantVerify.emergencyPassword)
    // Nothing to press: the entry needs a sign-in with the password.
    expect(document.querySelector('[data-slot="emergency-access"]')).toBeNull()
    expect(button(t.tenantVerify.useEmergency)).toBeNull()
  })

  it('is offered apart from the verification, and says what it is', async () => {
    await boot()
    await chooseGlobex()
    const section = document.querySelector('[data-slot="emergency-access"]')!
    expect(section).not.toBeNull()
    expect(section.textContent).toContain(t.tenantVerify.emergencyTitle)
    // One hour, administration only, the other administrators are told.
    expect(section.textContent).toContain(t.tenantVerify.emergencyHelp)
    expect(button(t.tenantVerify.useEmergency)).not.toBeNull()
    // The ways of the verification are where they were.
    expect(button(t.tenantVerify.continueWith('Globex ID'))).not.toBeNull()
  })

  it('is its own request, then opens the administration only, under a bar with the end time', async () => {
    const fx = await boot()
    withPasskey()
    await chooseGlobex()
    await click(button(t.tenantVerify.useEmergency))
    await settle(() => document.querySelector('[data-slot="emergency-banner"]') !== null, 'the bar')
    const globex = fx.data.admin.tenants.find((x) => x.slug === 'globex')!
    const begin = fx.requests.find((r) => r.url === '/api/session/emergency/begin')
    expect(begin && JSON.parse(begin.body ?? '{}')).toEqual({ tenant: globex.id })
    expect(fx.requests.some((r) => r.url.startsWith('/api/session/emergency/finish?ceremony='))).toBe(true)
    // Never the verification's own passkey call.
    expect(fx.requests.some((r) => r.url.startsWith('/api/session/verify/passkey/'))).toBe(false)
    const bar = document.querySelector('[data-slot="emergency-banner"]')!
    expect(bar.textContent).toContain('Globex')
    expect(bar.textContent).toContain(t.emergency.more)
    // On a phone the bar has no room for the sentence: the hour it ends at is said on its own, and the way out is a
    // button with a name.
    expect(bar.querySelector('[data-slot="emergency-until"]')?.textContent).toMatch(/\d{1,2}:\d{2}/)
    expect(bar.querySelector('button')?.getAttribute('aria-label')).toBe(t.emergency.leave)
    // The tab is in the administration, and nothing of the organization's content was asked.
    await settle(() => window.location.pathname === '/o/globex/admin', 'the administration, in its address')
    expect(text()).not.toContain('Globex 公告')
    expect(text()).not.toContain(tc.sections.spaces)
    await settle(() => text().includes(tc.members.emergencyTitle) || text().includes(tc.sections.users), 'the console')
    // Once it is in, nothing that reads the organization's spaces is asked (the tab left the app that does).
    const settled = fx.requests.length
    await act(async () => void (await new Promise((r) => setTimeout(r, 200))))
    expect(
      fx.requests.slice(settled).filter((r) => r.url.startsWith('/api/spaces') || r.url.startsWith('/api/notif')),
    ).toEqual([])
    // Leaving goes home, which asks nothing.
    await click(button(t.emergency.leave))
    await settle(() => document.querySelector('[data-slot="emergency-banner"]') === null, 'the bar going')
  })
})
