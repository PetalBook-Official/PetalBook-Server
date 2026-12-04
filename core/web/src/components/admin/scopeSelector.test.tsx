// @vitest-environment jsdom
import { act } from 'react'
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { Route, Routes } from 'react-router'
import type { FixtureData } from '@/api/fixtures/data/model'
import { SidebarProvider } from '@/components/ui/sidebar'
import { tt } from '@/i18n/tenants'
import { click, installDomShims, locationText, mount, settle, type FxMounted } from '@/testing/harness'
import { addPerson, addTenant, asTenantAdmin, tenancyOn } from '@/testing/adminScene'
import { AdminGate } from './AdminGate'
import { UserMenu } from '@/components/layout/UserMenu'
import { t } from '@/i18n'
import { tc } from '@/i18n/console'
import { tr } from '@/i18n/roles'
import { MEMBER_PERMISSIONS } from '@/api/fixtures/data/people'

// The console's scope selector: the site and every tenant the person administers, chosen from the header. A choice is
// an address, so the scope survives a reload, and the requests of each scope carry their own header.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
})

const routes = (
  <SidebarProvider>
    <Routes>
      <Route path="/admin/*" element={<AdminGate />} />
      <Route path="*" element={<div>elsewhere</div>} />
    </Routes>
  </SidebarProvider>
)

const ids: Record<string, string> = {}
// `member`: the person at the console is one of Acme's people (else their reach there is the scope list alone).
async function open(path: (id: Record<string, string>) => string, scene: (d: FixtureData) => void, member = true) {
  await m?.unmount()
  m = await mount(routes, {
    signIn: true,
    fixtures: {
      mode: 'accounts',
      empty: true,
      data: (d) => {
        tenancyOn(d)
        ids.acme = addTenant(d, 'acme', 'Acme').id
        ids.beta = addTenant(d, 'beta', 'Beta Labs').id
        scene(d)
        // Acme has someone to list besides the person at the console.
        if (!member && d.auth.users.length < 2) addPerson(d, 'ines')
        // An organization's people are its memberships (3.7); the person at the console is not one of them (their reach is the scope list).
        d.admin.members[ids.acme] = d.auth.users.slice(member ? 0 : 1, 2).map((u) => ({
          userId: u.id,
          role: 'member',
          via: 'invite',
          state: 'active',
          emergency: false,
          joined: '2026-01-01T00:00:00Z',
        }))
      },
    },
    entries: () => [path(ids)],
  })
}

// The selector as a person sees it: its button (or, with one place only, its name).
const trigger = () => document.querySelector<HTMLElement>('[data-slot="scope-bar"] [data-slot="dropdown-menu-trigger"]')
const bar = () => document.querySelector<HTMLElement>('[data-slot="scope-bar"]')
const items = () => [...document.querySelectorAll<HTMLElement>('[role="menuitemradio"]')]
const label = (el: Element) => el.querySelector('[data-slot="scope-name"]')?.textContent
const choose = async (name: string) => {
  await settle(() => trigger() !== null, 'the selector')
  await click(trigger())
  await settle(() => items().some((i) => label(i) === name), `the choice ${name}`)
  await click(items().find((i) => label(i) === name))
  await settle(() => items().length === 0, 'the menu closed')
}
const adminCalls = () =>
  m!.requests.filter(
    (r) =>
      r.url.startsWith('/api/users') ||
      r.url.startsWith('/api/invites') ||
      /^\/api\/admin\/tenants\/[^/]+\/members/.test(r.url),
  )

// A site administrator who administers two tenants of their own besides.
const dual = (d: FixtureData) => void d.admin.scopeTenants.push(ids.acme, ids.beta)

describe("the console's scope selector", () => {
  it('lists the site, then the tenants the person administers by name, and the current one is checked', async () => {
    await open(() => '/admin/users/all', dual)
    await settle(() => trigger() !== null, 'the selector')
    expect(trigger()!.getAttribute('aria-label')).toBe(tt.scope.selector.current(tt.scope.selector.site))
    await click(trigger())
    await settle(() => items().length === 3, 'the three choices')
    expect(items().map(label)).toEqual([tt.scope.selector.site, 'Acme', 'Beta Labs'])
    expect(items().map((i) => i.getAttribute('aria-checked'))).toEqual(['true', 'false', 'false'])
  })

  it("switching changes the requests' scope header, and back leaves none", async () => {
    await open(() => '/admin/users/all', dual)
    await settle(() => adminCalls().length > 0, 'the people of the site')
    for (const r of adminCalls()) expect(r.scope).toBeFalsy()

    await choose('Acme')
    await settle(() => locationText() === `/admin/t/${ids.acme}/users`, 'in Acme')
    await settle(() => adminCalls().some((r) => r.scope === `tenant:${ids.acme}`), "Acme's people, in its scope")
    expect(trigger()!.getAttribute('aria-label')).toBe(tt.scope.selector.current('Acme'))

    await choose('Beta Labs')
    await settle(() => locationText() === `/admin/t/${ids.beta}/users`, 'in Beta')
    await settle(() => adminCalls().some((r) => r.scope === `tenant:${ids.beta}`), "Beta's people, in its scope")

    const before = m!.requests.length
    await choose(tt.scope.selector.site)
    await settle(() => locationText() === '/admin/users', 'back in the site')
    // The site's own cache is kept (fresh), and read again it carries no scope; the tenants' are not shown here.
    await act(() => m!.qc.refetchQueries({ type: 'all' }))
    expect(m!.requests.length).toBeGreaterThan(before)
    // Nothing read after the way back carries a scope, and the scope list itself never did.
    expect(m!.requests.slice(before).filter((r) => r.scope)).toEqual([])
    for (const r of m!.requests.filter((x) => x.url.startsWith('/api/admin/scopes'))) expect(r.scope).toBeFalsy()
  })

  it('keeps the scope in the address: a reload, or a shared link, opens the console in it', async () => {
    await open((id) => `/admin/t/${id.beta}/users/all`, dual)
    await settle(() => trigger()?.getAttribute('aria-label') === tt.scope.selector.current('Beta Labs'), 'Beta chosen')
    await settle(() => adminCalls().some((r) => r.scope === `tenant:${ids.beta}`), "Beta's people")
    expect(locationText()).toBe(`/admin/t/${ids.beta}/users/all`)
  })

  it("lets a tenant's administrator who holds a role in another tenant act there, and refuses any other", async () => {
    await open(
      (id) => `/admin/t/${id.acme}/users/all`,
      (d) => {
        asTenantAdmin(d)
        d.admin.scopeTenants.push(ids.acme)
      },
      false,
    )
    await settle(() => adminCalls().some((r) => r.scope === `tenant:${ids.acme}`), "Acme's people")
    expect(locationText()).toBe(`/admin/t/${ids.acme}/users/all`)
    await click(trigger())
    await settle(() => items().length === 2, 'the choices')
    expect(items().map(label)).toEqual(['Acme', 'Default'])

    // A tenant they hold nothing in is not theirs to enter: the address goes to their own console.
    await open(
      (id) => `/admin/t/${id.beta}/users/all`,
      (d) => {
        asTenantAdmin(d)
        d.admin.scopeTenants.push(ids.acme)
      },
      false,
    )
    await settle(() => locationText() === '/admin/users/all', 'sent to their own console')
    expect(adminCalls().filter((r) => r.scope)).toEqual([])
    // Their own tenant is the console without a scope.
    await choose('Acme')
    await settle(() => locationText() === `/admin/t/${ids.acme}/users`, 'in Acme')
    await choose('Default')
    await settle(() => locationText() === '/admin/users', 'in their own')
  })

  it('shows the one tenant a tenant administrator has as its name, without a menu', async () => {
    await open(() => '/admin/users/all', asTenantAdmin)
    await settle(() => bar() !== null, 'the strip')
    expect(bar()!.textContent).toBe('Default')
    expect(trigger()).toBeNull()
    expect(bar()!.querySelector('[role="group"]')?.getAttribute('aria-label')).toBe(tt.scope.selector.label)
  })

  it("shows a site administrator who administers no tenant of their own nothing, until they enter one's scope", async () => {
    await open(
      () => '/admin/users/all',
      () => {},
    )
    await settle(() => adminCalls().length > 0, 'the people')
    expect(bar()).toBeNull()
    // Entered from a tenant's page: the way back is in the menu.
    await open(
      (id) => `/admin/t/${id.acme}/users/all`,
      () => {},
    )
    await settle(() => trigger()?.getAttribute('aria-label') === tt.scope.selector.current('Acme'), 'Acme chosen')
    await click(trigger())
    await settle(() => items().length === 2, 'the choices')
    expect(items().map(label)).toEqual([tt.scope.selector.site, 'Acme'])
  })

  it("reads the list again when a person's role changes, rather than waiting out its freshness", async () => {
    await open(() => '/admin/users/all', dual)
    const asked = () => m!.requests.filter((r) => r.url === '/api/admin/scopes').length
    await settle(() => asked() === 1 && document.querySelectorAll('[data-user]').length > 0, 'the list and the people')
    const row = document.querySelector('[data-user]')!
    await click(row.querySelector(`button[aria-label*="${tc.table.more}"]`))
    await settle(
      () => [...document.querySelectorAll('[role="menuitem"]')].some((i) => i.textContent === tc.users.disable),
      'menu',
    )
    await click([...document.querySelectorAll('[role="menuitem"]')].find((i) => i.textContent === tc.users.disable))
    await settle(() => asked() === 2, 'the list asked again')
  })

  it('truncates a long name instead of widening the page, and keeps it whole in the title', async () => {
    const long = 'An organisation with a very long name that would not fit in any header'
    await open(
      () => '/admin/users/all',
      (d) => {
        d.admin.tenants.find((t) => t.id === ids.acme)!.name = long
        dual(d)
      },
    )
    await settle(() => trigger() !== null, 'the selector')
    await choose(long)
    await settle(() => trigger()?.getAttribute('aria-label') === tt.scope.selector.current(long), 'chosen')
    expect(trigger()!.title).toBe(long)
    expect(trigger()!.querySelector('span')?.className).toContain('truncate')
  })

  describe('for a member of one tenant who administers another', () => {
    // Only a member in their own tenant: no key of their own, a role in Acme.
    const memberOf = (d: FixtureData) => {
      const me = d.auth.users[0]
      me.siteAdmin = false
      me.role = 'member'
      me.permissions = MEMBER_PERMISSIONS
    }
    const menu = (
      <SidebarProvider>
        <UserMenu />
        <Routes>
          <Route path="/admin/*" element={<AdminGate />} />
          <Route path="*" element={<div>elsewhere</div>} />
        </Routes>
      </SidebarProvider>
    )
    const adminItem = () =>
      [...document.querySelectorAll('[role="menuitem"]')].find((i) => i.textContent === t.userMenu.admin)
    const openMenu = async (to: string, scene: (d: FixtureData) => void) => {
      await m?.unmount()
      m = await mount(menu, {
        signIn: true,
        fixtures: {
          mode: 'accounts',
          empty: true,
          data: (d) => {
            tenancyOn(d)
            ids.acme = addTenant(d, 'acme', 'Acme').id
            ids.beta = addTenant(d, 'beta', 'Beta Labs').id
            scene(d)
          },
        },
        entries: () => [to],
      })
    }
    const userButton = () => document.querySelector<HTMLElement>('[data-slot="dropdown-menu-trigger"]')

    it('opens the console in the first tenant they administer, and only that one', async () => {
      await open(
        () => '/admin/users',
        (d) => {
          memberOf(d)
          d.admin.scopeTenants.push(ids.acme)
        },
      )
      await settle(() => locationText() === `/admin/t/${ids.acme}/users`, 'in Acme')
      await settle(() => adminCalls().some((r) => r.scope === `tenant:${ids.acme}`), "Acme's people, in its scope")
      expect(bar()!.textContent).toBe('Acme')
      expect(trigger()).toBeNull()
      // They are in their console, not a site administrator acting in a tenant's: no bar that leads to the site's page.
      expect(document.querySelector('[data-slot="scope-banner"]')).toBeNull()
      // Their own tenant and any other is not theirs to act in: the address goes to Acme.
      await open(
        (id) => `/admin/t/${id.beta}/users/all`,
        (d) => {
          memberOf(d)
          d.admin.scopeTenants.push(ids.acme)
        },
      )
      await settle(() => locationText().startsWith(`/admin/t/${ids.acme}/`), 'sent to Acme')
      expect(adminCalls().filter((r) => r.scope && r.scope !== `tenant:${ids.acme}`)).toEqual([])
    })

    const inviteButton = () => [...document.querySelectorAll('a')].find((a) => a.textContent === tc.users.invite)
    const rowMenus = () => document.querySelectorAll(`button[aria-label*="${tc.members.more}"]`)
    const checks = () => document.querySelectorAll('tbody input[type="checkbox"], tbody [role="checkbox"]')

    it("offers a person who administers only B all of B's controls, from the keys B gives them", async () => {
      await open(
        () => '/admin/users',
        (d) => {
          memberOf(d)
          d.admin.scopeTenants.push(ids.acme)
        },
      )
      await settle(() => document.querySelectorAll('[data-member]').length > 0, "Acme's people")
      expect(inviteButton()).toBeDefined()
      expect(rowMenus().length).toBeGreaterThan(0)
    })

    it('settles in the scope when the person is also one of its people: no redirect between the two addresses', async () => {
      // A member of Acme (their current organization) who administers Acme by the list of scopes: "/admin" leads
      // to "/admin/t/acme" and the scope's own address must not lead back (it did, without end).
      await open(
        () => '/admin/users',
        (d) => {
          memberOf(d)
          d.admin.scopeTenants.push(ids.acme)
        },
      )
      await settle(() => locationText() === `/admin/t/${ids.acme}/users`, 'in the scope')
      await settle(() => document.querySelectorAll('[data-member]').length > 0, "Acme's people")
      // Nothing keeps going once it has settled: a bounded number of requests in all, and none more after a pause.
      const count = () => m!.requests.length
      const at = count()
      await new Promise((r) => setTimeout(r, 400))
      expect(count()).toBe(at)
      expect(at).toBeLessThan(60)
      expect(locationText()).toBe(`/admin/t/${ids.acme}/users`)
    })

    it('offers a narrow role in B no write control, whatever their own tenant gives', async () => {
      await open(
        () => '/admin/users',
        (d) => {
          // An administrator of their own tenant, with only the keys to read in Acme.
          asTenantAdmin(d)
          d.admin.scopeTenants.push(ids.acme)
          d.admin.scopeKeys[ids.acme] = ['tenant.settings.read', 'tenant.users.read']
        },
        false, // their own tenant is the default one: they hold a role in Acme, they are not one of its people
      )
      await settle(() => locationText() === '/admin/users', 'in their own console')
      await settle(() => inviteButton() !== undefined, "their own tenant's invite")
      await open(
        (id) => `/admin/t/${id.acme}/users`,
        (d) => {
          asTenantAdmin(d)
          d.admin.scopeTenants.push(ids.acme)
          d.admin.scopeKeys[ids.acme] = ['tenant.settings.read', 'tenant.users.read']
        },
        false, // their own tenant is the default one: they hold a role in Acme, they are not one of its people
      )
      await settle(() => document.querySelectorAll('[data-member]').length > 0, "Acme's people")
      expect(inviteButton()).toBeUndefined()
      // Reading a person's roles is theirs (it needs the key to read people); every other action of the row is a write.
      await click(rowMenus()[0])
      await settle(() => document.querySelectorAll('[role="menuitem"]').length > 0, 'the menu')
      expect([...document.querySelectorAll('[role="menuitem"]')].map((i) => i.textContent)).toEqual([tr.subject.manage])
      expect(checks().length).toBe(0)
    })

    it('shows the way into the console in their menu; someone who administers nothing gets neither', async () => {
      await openMenu('/', (d) => {
        memberOf(d)
        d.admin.scopeTenants.push(ids.acme)
      })
      await settle(() => userButton() !== null, 'the user menu')
      await click(userButton())
      await settle(() => adminItem() !== undefined, 'the console item')

      await openMenu('/admin', memberOf)
      await settle(() => m!.requests.some((r) => r.url === '/api/admin/scopes'), 'the scope list asked')
      await settle(() => userButton() !== null, 'the user menu')
      await click(userButton())
      await settle(() => document.querySelectorAll('[role="menuitem"]').length > 0, 'the menu')
      expect(adminItem()).toBeUndefined()
      // And the address is one that does not exist.
      await settle(() => document.body.textContent?.includes('elsewhere') === false, 'no page')
      expect(locationText().startsWith('/admin/t/')).toBe(false)
    })
  })
})
