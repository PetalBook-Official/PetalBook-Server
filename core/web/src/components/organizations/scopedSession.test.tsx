// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { markSignedIn } from '@/api/client'
import { fixtureFetch } from '@/api/fixtures/fetch'
import { MOCK_ADMIN } from '@/api/fixtures/data/people'
import { sharedSpace, type FixtureData } from '@/api/fixtures/data/model'
import { createFixtureServer } from '@/api/fixtures/server'
import { torg } from '@/i18n/orgs'
import { click, installDomShims, settle } from '@/testing/harness'
import { addTenant } from '@/testing/adminScene'

// A session an organization's single sign-on made by its domain rule is for that organization only (docs/api.md,
// "SSO onto an existing account"): the app says so in a bar above everything, with the way to sign in to the whole
// account, instead of showing the refusals of the rest as errors.

beforeAll(installDomShims)

let host: HTMLElement | undefined
let root: Root | undefined
const realFetch = globalThis.fetch

beforeEach(() => localStorage.clear())
afterEach(async () => {
  if (root) await act(async () => root!.unmount())
  host?.remove()
  document.body.innerHTML = ''
  globalThis.fetch = realFetch
  markSignedIn()
  root = host = undefined
  vi.resetModules()
})

async function boot(scoped: boolean) {
  let org = ''
  const fx = createFixtureServer({
    now: () => Date.now(),
    mode: 'accounts',
    data: (d: FixtureData) => {
      const t = addTenant(d, 'acme', 'Acme')
      org = t.id
      d.admin.members[t.id] = [
        {
          userId: d.auth.users[0].id,
          role: 'member',
          via: 'sso',
          state: 'active',
          emergency: false,
          joined: '2026-11-01T09:00:00Z',
        },
      ]
      sharedSpace(d, 'editor', 'Acme 手册').tenant = t.id
    },
  })
  globalThis.fetch = fixtureFetch(fx)
  const login = await globalThis.fetch('/api/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ identifier: MOCK_ADMIN.username, password: MOCK_ADMIN.password }),
  })
  expect(login.status).toBe(200)
  if (scoped) fx.data.auth.scoped = org
  window.history.pushState({}, '', '/')
  const { default: App } = await import('@/App')
  host = document.createElement('div')
  document.body.appendChild(host)
  root = createRoot(host)
  await act(async () => root!.render(<App />))
  return fx
}

const banner = () => document.querySelector<HTMLElement>('[data-slot="scoped-banner"]')

describe('a session for one organization only', () => {
  it('says so, and signs out to the sign-in page that does not send them back through the organization', async () => {
    const fx = await boot(true)
    await settle(() => banner() !== null, 'the bar')
    expect(banner()!.textContent).toContain(torg.scoped.notice('Acme'))
    expect(document.documentElement.dataset.scoped).toBe('')
    const out = [...banner()!.querySelectorAll('button')].find((b) => b.textContent?.includes(torg.scoped.signInFully))
    await click(out!)
    await settle(() => window.location.pathname === '/login', 'the sign-in page')
    expect(window.location.search).toBe('?local=1')
    expect(fx.data.auth.signedIn).toBeFalsy()
  })

  it('is not there for a session of the account', async () => {
    await boot(false)
    await settle(() => document.querySelector('[data-slot="tenant-switcher"]') !== null, 'the app')
    expect(banner()).toBeNull()
    expect(document.documentElement.dataset.scoped).toBeUndefined()
  })
})
