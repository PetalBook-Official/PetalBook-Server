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
import { click, installDomShims, settle } from '@/testing/harness'
import { addTenant } from '@/testing/adminScene'
import { PlaceList } from './TenantSwitcher'

// The organization the app acts in: the switcher at the top of the sidebar, the header every request carries, and a
// cache of each organization's own, against the fixture server.

beforeAll(installDomShims)

let host: HTMLElement | undefined
let root: Root | undefined
const realFetch = globalThis.fetch

beforeEach(() => {
  localStorage.clear()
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

async function boot(scene?: (d: FixtureData) => void): Promise<FixtureServer> {
  const fx = createFixtureServer({ now: () => Date.now(), mode: 'accounts', data: (d) => void scene?.(d) })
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

// The administrator is in Acme and Globex; each has a space, and the personal home has the demo's own.
function twoOrganisations(d: FixtureData) {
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
  }
}

describe('the organization switcher', () => {
  it('is not there for a person who has only their own home', async () => {
    await boot()
    await settle(
      () =>
        text().includes(t.spaces.switcher) ||
        document.querySelector('[aria-label^="' + t.spaces.switcher + '"]') !== null,
      'the shell',
    )
    expect(switcher()).toBeNull()
  })

  it('shows the current organization, and what the lists hold is its own', async () => {
    const fx = await boot(twoOrganisations)
    await settle(() => switcher() !== null, 'the switcher')
    const acme = fx.data.admin.tenants.find((x) => x.slug === 'acme')!
    // The organization they act in without choosing: the first they are in.
    expect(switcher()!.textContent).toContain('Acme')
    await settle(() => text().includes('Acme 手册'), "Acme's space")
    expect(text()).not.toContain('Globex 公告')
    // Every request names it, the session's first read excepted (nothing is known yet then).
    const spaces = fx.requests.filter((r) => r.method === 'GET' && r.url === '/api/spaces')
    expect(spaces.length).toBeGreaterThan(0)
    for (const r of spaces) expect(r.tenant).toBe(acme.id)
    expect(fx.requests.find((r) => r.url === '/api/session')?.tenant).toBeNull()
  })

  it('switching reads the other organization in a cache of its own, and tells the server', async () => {
    const fx = await boot(twoOrganisations)
    await settle(() => text().includes('Acme 手册'), "Acme's space")
    const globex = fx.data.admin.tenants.find((x) => x.slug === 'globex')!
    await click(switcher())
    await settle(() => document.querySelectorAll('[role="menuitemradio"]').length === 3, 'the places')
    const labels = [...document.querySelectorAll('[role="menuitemradio"]')].map((e) => e.textContent)
    expect(labels[0]).toContain(t.tenantSwitcher.home)
    const before = fx.requests.length
    await click([...document.querySelectorAll('[role="menuitemradio"]')].find((e) => e.textContent?.includes('Globex')))
    await settle(() => text().includes('Globex 公告'), "Globex's space")
    // None of the first organization's data stays on screen, and the requests since carry the new one.
    expect(text()).not.toContain('Acme 手册')
    expect(switcher()!.textContent).toContain('Globex')
    const since = fx.requests.slice(before)
    const put = since.find((r) => r.method === 'PUT' && r.url === '/api/session/tenant')
    expect(put && JSON.parse(put.body ?? '{}')).toEqual({ tenant: globex.id })
    for (const r of since.filter((x) => x.method === 'GET' && x.url === '/api/spaces')) expect(r.tenant).toBe(globex.id)
    // The session was read again in the new organization.
    expect(since.some((r) => r.url === '/api/session' && r.tenant === globex.id)).toBe(true)
    expect(fx.data.auth.currentTenant).toBe(globex.id)
  })

  it('the personal home is a place too, with the personal spaces', async () => {
    const fx = await boot(twoOrganisations)
    await settle(() => switcher() !== null, 'the switcher')
    await click(switcher())
    await settle(() => document.querySelectorAll('[role="menuitemradio"]').length === 3, 'the places')
    await click(
      [...document.querySelectorAll('[role="menuitemradio"]')].find((e) =>
        e.textContent?.includes(t.tenantSwitcher.home),
      ),
    )
    await settle(() => switcher()!.textContent!.includes(t.tenantSwitcher.home), 'the home')
    await settle(() => text().includes(fx.data.spaces[0].info.name), 'the personal space')
    expect(text()).not.toContain('Acme 手册')
  })
})

// The administrator is in `n` organizations, so the switcher has n + 1 places with their personal home.
function organisations(n: number) {
  return (d: FixtureData) => {
    for (let i = 1; i <= n; i++) {
      const org = addTenant(d, `org${String(i).padStart(2, '0')}`, `Organization ${i}`)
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
      sharedSpace(d, 'owner', `Space ${i}`).tenant = org.id
    }
  }
}

describe('the list of places on a larger screen', () => {
  it('is a menu, with no search box, up to eight places', async () => {
    await boot(organisations(7))
    await settle(() => switcher() !== null, 'the switcher')
    await click(switcher())
    await settle(() => document.querySelectorAll('[role="menuitemradio"]').length === 8, 'eight places')
    expect(document.querySelector('input[type="search"]')).toBeNull()
  })

  it('has a search box past eight, which finds an organization by its name', async () => {
    await boot(organisations(9))
    await settle(() => switcher() !== null, 'the switcher')
    await click(switcher())
    await settle(() => document.querySelector('input[type="search"]') !== null, 'the search box')
    expect(document.querySelectorAll('[role="option"]')).toHaveLength(10)
    const box = document.querySelector<HTMLInputElement>('input[type="search"]')!
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(box, 'organization 7')
      box.dispatchEvent(new Event('input', { bubbles: true }))
    })
    expect([...document.querySelectorAll('[role="option"]')].map((r) => r.textContent)).toEqual(['Organization 7'])
    await click(document.querySelector('[role="option"] button'))
    await settle(() => switcher()!.textContent!.includes('Organization 7'), 'the organization chosen')
    expect(window.location.pathname.startsWith('/o/org07/')).toBe(true)
  })
})

describe('the sheet of places (a phone)', () => {
  const places = (n: number) =>
    Array.from({ length: n }, (_, i) => ({
      id: i === 0 ? '0000000000' : `T${i}`,
      slug: i === 0 ? '' : `org-${i}`,
      name: i === 0 ? 'Personal' : `Organization ${i}`,
      home: i === 0,
    }))

  async function render(n: number, onPick = vi.fn()) {
    host = document.createElement('div')
    document.body.appendChild(host)
    root = createRoot(host)
    await act(async () => root!.render(<PlaceList places={places(n)} current="0000000000" onPick={onPick} />))
    return onPick
  }

  it('has 44px rows and no search box with a few places', async () => {
    await render(4)
    expect(document.querySelector('input[type="search"]')).toBeNull()
    const rows = [...document.querySelectorAll('[role="option"] button')]
    expect(rows).toHaveLength(4)
    for (const r of rows) expect(r.className).toContain('min-h-11')
  })

  it('has a search box past 8 places, which narrows the rows', async () => {
    await render(12)
    const box = document.querySelector<HTMLInputElement>('input[type="search"]')!
    expect(box).not.toBeNull()
    await act(async () => {
      const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!
      set.call(box, 'organization 11')
      box.dispatchEvent(new Event('input', { bubbles: true }))
    })
    expect([...document.querySelectorAll('[role="option"]')].map((r) => r.textContent)).toEqual(['Organization 11'])
  })

  it('picking a row names the place', async () => {
    const onPick = await render(3)
    await click(document.querySelectorAll('[role="option"] button')[2])
    expect(onPick).toHaveBeenCalledWith('T2')
  })
})
