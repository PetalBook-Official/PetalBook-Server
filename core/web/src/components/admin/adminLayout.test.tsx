// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { Route, Routes } from 'react-router'
import { SidebarProvider } from '@/components/ui/sidebar'
import { tc } from '@/i18n/console'
import { click, installDomShims, locationText, mount, settle, type FxMounted } from '@/testing/harness'
import type { FixtureData } from '@/api/fixtures/data/model'
import { addPerson, asTenantAdmin } from '@/testing/adminScene'
import { AdminGate } from './AdminGate'

// The frame of the administration: a sidebar of sections with the pages of each along its top, a drawer on a phone, a
// rail that folds on a tablet.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
  vi.restoreAllMocks()
})

const routes = (
  <SidebarProvider>
    <Routes>
      <Route path="/admin/*" element={<AdminGate />} />
      <Route path="/s/:space/*" element={<div>a space</div>} />
      <Route path="*" element={<div>elsewhere</div>} />
    </Routes>
  </SidebarProvider>
)
const open = (path: string, scene?: (d: FixtureData) => void) =>
  mount(routes, { signIn: true, fixtures: { mode: 'accounts', data: (d) => void scene?.(d) }, entries: [path] })
// The signed-in person administers their own tenant only.
const tenantAdmin = (d: FixtureData) => {
  addPerson(d, 'second', { role: 'admin', siteAdmin: true })
  asTenantAdmin(d)
}
const sidebar = () => document.querySelector<HTMLElement>('aside[data-collapsed], aside')!
const links = (root: ParentNode = document) =>
  [...root.querySelectorAll(`nav[aria-label="${tc.nav}"] a`)].map((a) => a.textContent?.trim())
const tabs = () => [...document.querySelectorAll(`nav[aria-label="${tc.tabsLabel}"] a`)].map((a) => a.textContent)

describe('the administration frame', () => {
  it('is a sidebar of sections with its heading and a way back to the space, the open one marked', async () => {
    m = await open('/admin/groups')
    await settle(() => document.querySelector('[data-slot="admin-layout"]') !== null, 'the frame')
    expect(document.querySelector('h1')!.textContent).toBe(tc.sections.groups)
    expect(sidebar().textContent).toContain(tc.title)
    expect(sidebar().className).toContain('w-[232px]')
    const current = document.querySelector('nav [aria-current="page"]')!
    expect(current.textContent).toBe(tc.sections.groups)
    // The marked item is soft pink: the brand colour, with its icon.
    expect(current.className).toContain('text-brand')
    expect(current.querySelector('svg')!.getAttribute('class')).toContain('text-brand')
    // Every item has an icon of its own.
    expect(document.querySelectorAll(`nav[aria-label="${tc.nav}"] a svg`)).toHaveLength(links().length)
    const back = [...document.querySelectorAll('aside a')].find((a) =>
      a.getAttribute('aria-label')?.startsWith('返回'),
    )!
    expect(back.getAttribute('href')).toMatch(/^\/s\//)
    expect(back.textContent).toMatch(/^返回 /)
    await click(back)
    await settle(() => locationText().startsWith('/s/'), 'back in the space')
  })

  it("puts a section's pages along its top, and none when it has one", async () => {
    m = await open('/admin/users')
    await settle(() => locationText() === '/admin/users', 'the section')
    await settle(() => tabs().length === 3, 'the tabs')
    expect(tabs()).toEqual([tc.tabs.users.all, tc.tabs.users.invites, tc.tabs.users.deleted])
    expect(document.querySelector('nav a[aria-current="page"][href="/admin/users/all"]')).not.toBeNull()
    await click([...document.querySelectorAll('nav a')].find((a) => a.textContent === tc.tabs.users.deleted))
    await settle(() => locationText() === '/admin/users/deleted', 'the page')
    expect(document.title).toContain(tc.tabs.users.deleted)
    await m.unmount()
    m = await open('/admin/groups')
    await settle(() => document.querySelector('[data-slot="admin-layout"]') !== null, 'groups')
    expect(tabs()).toEqual([])
  })

  it("opens the home at /admin, and takes an unknown address there, or a section's own to the section", async () => {
    for (const [from, to] of [
      ['/admin/nothing', '/admin'],
      ['/admin/users/nothing', '/admin/users'],
      ['/admin/home', '/admin'],
      ['/admin', '/admin'],
    ] as const) {
      m = await open(from)
      await settle(() => document.querySelector('[data-slot="admin-layout"]') !== null, `${from}: the frame`)
      await settle(() => locationText() === to, `${from} -> ${to}`)
      await m.unmount()
      m = undefined
    }
  })

  it('falls back to the first section when the person holds no key that opens the home', async () => {
    m = await open('/admin', (d) => {
      d.auth.users[0].permissions = ['tenant.groups.read']
    })
    await settle(() => locationText() === '/admin/users', 'the first section, as before the home existed')
    expect(links()).not.toContain(tc.sections.home)
  })

  it('shows a tenant administrator the sections and pages of their tenant only', async () => {
    m = await open('/admin/storage', tenantAdmin)
    await settle(() => tabs().length > 0, 'the tabs')
    expect(tabs()).toEqual([tc.tabs.storage.manage, tc.tabs.storage.usage])
    expect(links()).not.toContain(tc.sections.security)
    // The pages of the server's own are not theirs: the address goes to the section.
    await m.unmount()
    m = await open('/admin/storage/rules', tenantAdmin)
    await settle(() => locationText() === '/admin/storage', 'sent back to the section')
  })

  it("hides the audit log from a tenant administrator while the site withholds it, and never from the site's", async () => {
    m = await open('/admin/audit', (d) => {
      tenantAdmin(d)
      d.features['features.tenantAudit'] = true
    })
    await settle(() => links().includes(tc.sections.audit), 'the audit section')
    await m.unmount()
    m = await open('/admin/audit', (d) => {
      tenantAdmin(d)
      d.features['features.tenantAudit'] = false
    })
    await settle(() => locationText() === '/admin', 'sent to the home')
    expect(links()).not.toContain(tc.sections.audit)
    await m.unmount()
    m = await open('/admin/audit', (d) => void (d.features['features.tenantAudit'] = false))
    await settle(() => links().includes(tc.sections.audit), 'the site still has it')
  })

  it('folds on a tablet, and the choice is kept in this browser', async () => {
    m = await open('/admin/groups')
    await settle(() => document.querySelector('[data-slot="admin-layout"]') !== null, 'the frame')
    const fold = () =>
      document.querySelector<HTMLButtonElement>(
        `aside button[aria-label="${tc.collapse}"], aside button[aria-label="${tc.expand}"]`,
      )!
    expect(fold().getAttribute('aria-expanded')).toBe('true')
    await click(fold())
    expect(sidebar().getAttribute('data-collapsed')).toBe('true')
    expect(sidebar().className).toContain('w-16')
    expect(localStorage.getItem('pb.admin.collapsed')).toBe('1')
    // A rail still names each item to a screen reader and a pointer.
    expect(document.querySelector(`nav a[aria-label="${tc.sections.groups}"]`)!.getAttribute('title')).toBe(
      tc.sections.groups,
    )
    await m.unmount()
    m = await open('/admin/groups')
    await settle(() => document.querySelector('[data-slot="admin-layout"]') !== null, 'again')
    expect(sidebar().getAttribute('data-collapsed')).toBe('true')
  })

  it('starts folded on a tablet that has no saved choice, and open on a desktop', async () => {
    vi.stubGlobal('innerWidth', 768)
    m = await open('/admin/groups')
    await settle(() => document.querySelector('[data-slot="admin-layout"]') !== null, 'the frame')
    expect(sidebar().getAttribute('data-collapsed')).toBe('true')
    await m.unmount()
    vi.stubGlobal('innerWidth', 1280)
    m = await open('/admin/groups')
    await settle(() => document.querySelector('[data-slot="admin-layout"]') !== null, 'the frame')
    expect(sidebar().getAttribute('data-collapsed')).toBeNull()
    vi.unstubAllGlobals()
  })

  it('is a drawer behind a menu button on a phone, which closes when a section is chosen', async () => {
    m = await open('/admin/groups')
    await settle(() => document.querySelector('[data-slot="admin-layout"]') !== null, 'the frame')
    const menu = document.querySelector<HTMLButtonElement>(`button[aria-label="${tc.menu}"]`)!
    // The button is the phone's: a finger-sized target, hidden from a desktop.
    expect(menu.className).toContain('size-10')
    expect(menu.closest('header')!.className).toContain('md:hidden')
    expect(document.querySelector('[data-slot="sheet-content"]')).toBeNull()
    await click(menu)
    await settle(() => document.querySelector('[data-slot="sheet-content"]') !== null, 'the drawer')
    const drawer = document.querySelector<HTMLElement>('[data-slot="sheet-content"]')!
    expect(links(drawer)).toContain(tc.sections.users)
    await click([...drawer.querySelectorAll('a')].find((a) => a.textContent === tc.sections.spaces))
    await settle(() => locationText().startsWith('/admin/spaces'), 'the section')
    await settle(() => document.querySelector('[data-slot="sheet-content"]') === null, 'the drawer is closed')
  })

  it('does not carry the app sidebar, and nothing in its frame is wider than the screen', async () => {
    m = await open('/admin/users')
    await settle(() => document.querySelector('[data-slot="admin-layout"]') !== null, 'the frame')
    expect(document.querySelector('[data-slot="sidebar"]')).toBeNull()
    const main = document.querySelector('main')!
    expect(main.className).toContain('min-w-0')
    // The tables scroll in a box of their own.
    await settle(() => document.querySelector('[data-slot="data-table"] .overflow-x-auto') !== null, 'the table')
  })
})

describe('the sidebar in groups', () => {
  const groupsOf = (root: ParentNode = document) =>
    [...root.querySelectorAll('[data-slot="nav-group"]')].map((g) => ({
      label: g.querySelector('[data-slot="nav-group-label"]')!.textContent,
      items: [...g.querySelectorAll('a')].map((a) => a.textContent?.trim()),
    }))

  it('puts the home first, outside every group, and the sections under their labels', async () => {
    m = await open('/admin/groups')
    await settle(() => document.querySelector('[data-slot="nav-group"]') !== null, 'the groups')
    const nav = document.querySelector(`aside nav[aria-label="${tc.nav}"]`)!
    // The first item is the home, a direct child of the list; the groups follow.
    expect(nav.querySelector('ul > li:first-child > a')!.textContent).toBe(tc.sections.home)
    expect(groupsOf(nav)).toEqual([
      { label: tc.groups.people, items: [tc.sections.users, tc.sections.groups, tc.sections.tenants] },
      { label: tc.groups.content, items: [tc.sections.spaces, tc.sections.storage] },
      {
        label: tc.groups.settings,
        items: [tc.sections.settings, tc.sections.security, tc.sections.mail, tc.sections.daily],
      },
      { label: tc.groups.oversight, items: [tc.sections.audit, tc.sections.status] },
    ])
    // A list under each label, named by it.
    for (const g of nav.querySelectorAll('[data-slot="nav-group"]')) {
      const label = g.querySelector('[data-slot="nav-group-label"]')!
      expect(g.querySelector('ul')!.getAttribute('aria-labelledby')).toBe(label.id)
    }
  })

  it('does not draw a group none of whose sections the person may open', async () => {
    m = await open('/admin/groups', (d) => {
      addPerson(d, 'second', { role: 'admin', siteAdmin: true })
      asTenantAdmin(d)
      d.features['features.tenantAudit'] = false
    })
    await settle(() => document.querySelector('[data-slot="nav-group"]') !== null, 'the groups')
    // A tenant administrator has no tenants, no server status and, with the audit withheld, nothing under Oversight.
    expect(groupsOf().map((g) => g.label)).toEqual([tc.groups.people, tc.groups.content, tc.groups.settings])
    expect(groupsOf()[0].items).toEqual([tc.sections.users, tc.sections.groups])
  })

  it('shows the labels to a screen reader only on the folded rail, with a line between the groups', async () => {
    localStorage.setItem('pb.admin.collapsed', '1')
    m = await open('/admin/groups')
    await settle(() => document.querySelector('[data-slot="nav-group"]') !== null, 'the groups')
    const labels = [...sidebar().querySelectorAll('[data-slot="nav-group-label"]')]
    expect(labels).toHaveLength(4)
    for (const l of labels) expect(l.className).toContain('sr-only')
    for (const g of sidebar().querySelectorAll('[data-slot="nav-group"]')) expect(g.className).toContain('border-t')
    // Open, the labels are seen and the groups are parted by room.
    await m.unmount()
    localStorage.setItem('pb.admin.collapsed', '0')
    m = await open('/admin/groups')
    await settle(() => document.querySelector('[data-slot="nav-group"]') !== null, 'the groups')
    for (const l of sidebar().querySelectorAll('[data-slot="nav-group-label"]'))
      expect(l.className).not.toContain('sr-only')
  })

  it('shows the same labels in the drawer of a phone', async () => {
    m = await open('/admin/groups')
    await settle(() => document.querySelector('[data-slot="admin-layout"]') !== null, 'the frame')
    await click(document.querySelector(`[aria-label="${tc.menu}"]`))
    await settle(() => document.querySelector('[role="dialog"] [data-slot="nav-group"]') !== null, 'the drawer')
    const drawer = document.querySelector('[role="dialog"]')!
    expect(groupsOf(drawer).map((g) => g.label)).toEqual([
      tc.groups.people,
      tc.groups.content,
      tc.groups.settings,
      tc.groups.oversight,
    ])
    // A row is at least 44 px tall on a phone.
    for (const a of drawer.querySelectorAll('nav a')) expect(a.className).toContain('h-11')
  })
})
