// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { Route, Routes } from 'react-router'
import type { FixtureData } from '@/api/fixtures/data/model'
import { SidebarProvider } from '@/components/ui/sidebar'
import { ta } from '@/i18n/admin'
import { tm } from '@/i18n/mail'
import { click, installDomShims, mount, settle, type, type FxMounted } from '@/testing/harness'
import { addTenant, ownRule, tenancyOn } from '@/testing/adminScene'
import { AdminGate } from './AdminGate'

// An organisation's own daily text interfaces (3.6) on the tenant's Daily text tab: whose interfaces its people get,
// the built-in ones that are switched on for it alone, an interface of its own with a key that is never shown again,
// and the page when the site has not allowed it.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
})

const to = tm.orgDaily
const d = ta.daily
const routes = (
  <SidebarProvider>
    <Routes>
      <Route path="/admin/*" element={<AdminGate />} />
      <Route path="*" element={<div>elsewhere</div>} />
    </Routes>
  </SidebarProvider>
)

let tenant = ''
async function open(scene?: (d: FixtureData, tenantId: string) => void) {
  m = await mount(routes, {
    signIn: true,
    fixtures: {
      mode: 'accounts',
      empty: true,
      data: (d) => {
        tenancyOn(d)
        tenant = addTenant(d, 'acme', 'Acme').id
        scene?.(d, tenant)
      },
    },
    entries: () => [`/admin/tenants/${tenant}/daily`],
  })
}

const text = () => document.body.textContent ?? ''
const source = () => document.querySelector('[data-slot="org-daily-source"]')?.getAttribute('data-source')
const input = (id: string) => document.getElementById(id) as HTMLInputElement
const byText = (selector: string, label: string) =>
  [...document.querySelectorAll<HTMLElement>(selector)].find((e) => e.textContent?.trim() === label) ?? null
const base = () => `/api/admin/tenants/${tenant}/daily`

describe("an organisation's own daily text interfaces", () => {
  it('is not set up here while the site has not allowed it, and says so', async () => {
    await open((d, id) => ownRule(d, id, 'features.ownDaily', { value: false }))
    await settle(() => text().includes(to.notAllowed), 'the notice')
    expect(document.querySelector('[data-slot="builtin"]')).toBeNull()
  })

  it("says the site's interfaces are used until one of its own is switched on, and switches a built-in one on for it", async () => {
    await open()
    await settle(() => source() === 'site', 'the source')
    expect(document.querySelector('[data-slot="org-daily-source"]')!.textContent).toBe(to.source.site)
    // The built-in interfaces are off until it switches one on.
    const sw = document.querySelector<HTMLElement>('[data-provider="hitokoto"] [role="switch"]')!
    expect(sw.getAttribute('aria-checked')).toBe('false')
    await click(sw)
    await settle(() => source() === 'own', 'its own')
    const put = m!.requests.find((r) => r.method === 'PUT' && r.url === `${base()}/providers/hitokoto`)!
    expect(JSON.parse(put.body!)).toEqual({ enabled: true })
    // Only this organisation's: the site's list is untouched.
    const site = m!.fx.call('GET', '/api/admin/daily').body as { providers: { enabled: boolean }[] }
    expect(site.providers.some((p) => p.enabled)).toBe(false)
  })

  it('saves an interface of its own with a key, and shows the key only as set', async () => {
    await open()
    await settle(() => document.querySelector('[data-slot="builtin"]') !== null, 'the page')
    await click(byText('button', d.addApi))
    await type(input('api-id'), 'quotes')
    await type(input('api-name'), 'Quotes')
    await type(input('api-url'), 'https://example.org/q')
    await type(input('api-text'), 'q')
    await click(byText('button', d.headerAdd))
    await type(
      document.querySelector<HTMLInputElement>('[data-slot="api-form"] input[placeholder="X-Api-Key"]')!,
      'X-Api-Key',
    )
    await type(
      document.querySelector<HTMLInputElement>('[data-slot="api-form"] input[type="password"]')!,
      'tenant-key-1',
    )
    await click(document.querySelector('[data-slot="api-form"] button[type="submit"]'))
    await settle(() => document.querySelector('[data-api="quotes"]') !== null, 'saved')
    const put = m!.requests.find((r) => r.method === 'PUT' && r.url === `${base()}/apis/quotes`)!
    expect(JSON.parse(put.body!)).toMatchObject({
      id: 'quotes',
      headers: [{ name: 'X-Api-Key', value: 'tenant-key-1' }],
    })
    expect(source()).toBe('own')
    const stored = m!.fx.call('GET', base()).body as { apis: { headers: unknown[] }[] }
    expect(JSON.stringify(stored)).not.toContain('tenant-key-1')
    expect(stored.apis[0].headers).toEqual([{ name: 'X-Api-Key', set: true }])
  })

  it("lends nobody the site's interfaces while daily.useSiteApis is off for it", async () => {
    await open((d, id) => ownRule(d, id, 'daily.useSiteApis', { value: false }))
    await settle(() => source() === 'none', 'the source')
    expect(document.querySelector('[data-slot="org-daily-source"]')!.textContent).toBe(to.source.none)
  })
})
