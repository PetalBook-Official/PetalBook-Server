// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { Route, Routes } from 'react-router'
import type { FixtureData } from '@/api/fixtures/data/model'
import { homeClean, homeWithProblems } from '@/api/fixtures/data/home'
import { SidebarProvider } from '@/components/ui/sidebar'
import { formatBytes } from '@/lib/bytes'
import { tc } from '@/i18n/console'
import { installDomShims, mount, settle, type FxMounted } from '@/testing/harness'
import { addTenant, asTenantAdmin, tenancyOn } from '@/testing/adminScene'
import { AdminGate } from '../AdminGate'
import { resetChartChoice } from './TrendChart'

// The administration's home: its blocks follow the keys the caller holds, an unhealthy card is told in words with an icon,
// "View all" goes to the page that lists the same thing (inside the scope the page is in), a count that was cut shows
// as 99+, and with nothing wrong the block says so and what it checked.

beforeAll(installDomShims)
beforeEach(() => {
  localStorage.clear()
  resetChartChoice()
})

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

let acme = ''
async function open(path: string | ((id: string) => string), scene: (d: FixtureData) => void = homeWithProblems) {
  m = await mount(routes, {
    signIn: true,
    fixtures: {
      mode: 'accounts',
      data: (d) => {
        tenancyOn(d)
        acme = addTenant(d, 'acme', 'Acme').id
        scene(d)
      },
    },
    entries: () => [typeof path === 'string' ? path : path(acme)],
  })
  await settle(() => document.querySelector('[data-slot="home"]') !== null, 'the home')
}
const q = (sel: string) => document.querySelector<HTMLElement>(sel)
const all = (sel: string) => [...document.querySelectorAll<HTMLElement>(sel)]
const cards = () => all('[data-slot="attention-card"]')
const card = (kind: string) => q(`[data-kind="${kind}"] [data-slot="attention-card"]`)!
const blocks = () => all('[data-slot="home"] section[data-slot^="home-"]').map((s) => s.getAttribute('data-slot'))

describe("the site's home", () => {
  it('answers the questions in order: attention, capacity, activity, sensitive actions, the server', async () => {
    await open('/admin')
    expect(blocks()).toEqual(['home-attention', 'home-capacity', 'home-activity', 'home-sensitive', 'home-server'])
    expect(document.querySelector('h1')!.textContent).toBe(tc.sections.home)
    // The home is the marked item of the sidebar.
    expect(q('nav[aria-label] [aria-current="page"]')!.textContent).toBe(tc.sections.home)
  })

  it('tells a card in trouble with an icon, the words, the count and a border, never by colour alone', async () => {
    await open('/admin')
    const c = card('syncFailed')
    expect(c.getAttribute('data-state')).toBe('attention')
    expect(c.querySelector('svg')).not.toBeNull()
    expect(c.textContent).toContain(tc.dashboard.attention.needsAction)
    expect(c.querySelector('[data-slot="tile-count"]')!.textContent).toBe('2')
    expect(c.className).toContain('border-l-4')
    // The sample names the space, with the tenant it is in across the site.
    expect(c.textContent).toContain('Acme 手册')
    expect(c.textContent).toContain(tc.dashboard.attention.in('Acme'))
    expect(cards().map((x) => x.closest('[data-kind]')!.getAttribute('data-kind'))).toEqual([
      'syncFailed',
      'remoteOffline',
      'contentSetAside',
      'pastDeadline',
      'mailNotSent',
      'certificateExpiring',
      'repoProviderFailing',
      'tokenExpiring',
      'domainTrouble',
      'jobsFailed',
      'tenantsOver',
    ])
  })

  it('sends "View all" to the page of the same list, seeded with its filter', async () => {
    await open('/admin')
    const to = (kind: string) => card(kind).querySelector('a[data-slot="view-all"]')!.getAttribute('href')
    expect(to('syncFailed')).toBe('/admin/spaces/all?remote=error')
    expect(to('remoteOffline')).toBe('/admin/spaces/all?remote=offline')
    expect(to('contentSetAside')).toBe('/admin/spaces/all?remote=rescued')
    expect(to('pastDeadline')).toBe('/admin/spaces/all?filter=overdue')
    expect(to('mailNotSent')).toBe('/admin/mail/mail')
    expect(to('certificateExpiring')).toBe('/admin/security/providers')
    expect(to('repoProviderFailing')).toBe('/admin/storage/connections')
    expect(to('tokenExpiring')).toBe('/admin/security/access')
    expect(to('domainTrouble')).toBe('/admin/tenants/domains')
    expect(to('tenantsOver')).toBe('/admin/tenants/tenants')
    // The sensitive actions and the people near a limit have theirs.
    expect(q('[data-slot="home-sensitive"] a[data-slot="view-all"]')!.getAttribute('href')).toBe(
      '/admin/audit/audit?sensitive=1',
    )
    expect(q('[data-slot="marked-people"] a[data-slot="view-all"]')!.getAttribute('href')).toBe(
      '/admin/storage/usage?near=1',
    )
    // A tenant over a limit leads to its own page.
    expect(card('tenantsOver').querySelector('a[data-slot="attention-row"]')!.getAttribute('href')).toBe(
      `/admin/tenants/${acme}`,
    )
  })

  it('shows a count that was cut as 99+', async () => {
    await open('/admin', (d) => {
      homeWithProblems(d)
      d.admin.home.problems.syncFailed = Array.from({ length: 130 }, (_, i) => ({
        tenant: 'default',
        id: `S${i}`,
        name: `Space ${i}`,
      }))
    })
    expect(card('syncFailed').querySelector('[data-slot="tile-count"]')!.textContent).toBe('99+')
    // Only a sample is listed.
    expect(card('syncFailed').querySelectorAll('[data-slot="attention-row"]')).toHaveLength(5)
  })

  it('has the server, the clones and the disk only for the site', async () => {
    await open('/admin')
    expect(q('[data-slot="home-server"]')!.textContent).toContain('fixture')
    expect(all('[data-meter]').map((x) => x.getAttribute('data-meter'))).toEqual([
      'people',
      'spaces',
      'bytes',
      'heldBytes',
      'assetCache',
    ])
    expect(q('[data-slot="disk"]')).not.toBeNull()
  })

  it('prints a meter as used of limit with its state in words, near and over', async () => {
    await open('/admin', (d) => {
      homeWithProblems(d)
      d.admin.home.clonesBudget = 7e9 // 6.4 GB held is 91 %
    })
    const held = q('[data-meter="heldBytes"]')!
    expect(held.getAttribute('data-state')).toBe('near')
    expect(held.querySelector('[data-slot="meter-reading"]')!.textContent).toBe(
      tc.dashboard.capacity.reading(formatBytes(6.4e9), formatBytes(7e9), 91),
    )
    expect(held.querySelector('[data-slot="meter-state"]')!.textContent).toBe(tc.dashboard.capacity.near)
    expect(held.querySelector('[data-slot="meter-state"] svg')).not.toBeNull()
    expect(held.className).toContain('border-l-4')
  })
})

describe('a scope and the keys', () => {
  it("has an organisation's own problems only, with no server and no site-only kinds, inside its scope", async () => {
    await open((id) => `/admin/t/${id}`)
    expect(blocks()).toEqual(['home-attention', 'home-capacity', 'home-activity', 'home-sensitive'])
    const kinds = cards().map((x) => x.closest('[data-kind]')!.getAttribute('data-kind'))
    expect(kinds).toContain('remoteOffline')
    expect(kinds).toContain('orgOver')
    expect(kinds).toContain('joinRequests')
    expect(kinds).not.toContain('tenantsOver')
    expect(kinds).not.toContain('tokenExpiring')
    expect(kinds).not.toContain('repoProviderFailing')
    // Another tenant's failing space is not here, and no row names its tenant.
    expect(q('[data-kind="syncFailed"]')!.textContent).toContain('Acme 手册')
    expect(q('[data-kind="syncFailed"]')!.textContent).not.toContain(tc.dashboard.attention.in('Acme'))
    // The links stay in the scope.
    expect(card('remoteOffline').querySelector('a[data-slot="view-all"]')!.getAttribute('href')).toBe(
      `/admin/t/${acme}/spaces/all?remote=offline`,
    )
    expect(card('mailNotSent').querySelector('a[data-slot="view-all"]')!.getAttribute('href')).toBe(
      `/admin/t/${acme}/settings/mail`,
    )
    expect(card('joinRequests').querySelector('a[data-slot="view-all"]')!.getAttribute('href')).toBe(
      `/admin/t/${acme}/users/all`,
    )
    // Sent with the scope header, like the rest of the console.
    expect(m!.requests.find((r) => r.url.startsWith('/api/admin/dashboard'))!.scope).toBe(`tenant:${acme}`)
    // The site's own sensitive row (a provider) is not an organisation's to see.
    expect(all('[data-slot="home-sensitive"] li').map((x) => x.getAttribute('data-kind'))).toEqual(['member_changed'])
  })

  it('follows the keys: a role that holds only spaces.read sees the three remote checks and nothing else', async () => {
    await open('/admin', (d) => {
      homeWithProblems(d)
      d.auth.users[0].permissions = ['tenant.spaces.read']
      d.auth.users[0].siteAdmin = false
    })
    expect(blocks()).toEqual(['home-attention'])
    expect(q('[data-slot="attention-checked"]')).toBeNull() // something is wrong in the spaces: no quiet line
    expect(cards().map((x) => x.closest('[data-kind]')!.getAttribute('data-kind'))).toEqual([
      'syncFailed',
      'contentSetAside',
    ])
  })

  it('has no sensitive block without the audit key, or while the audit is off for the organisation', async () => {
    await open('/admin', (d) => {
      homeWithProblems(d)
      asTenantAdmin(d)
      d.features['features.tenantAudit'] = false
    })
    expect(blocks()).not.toContain('home-sensitive')
    await m!.unmount()
    await open('/admin', (d) => {
      homeWithProblems(d)
      asTenantAdmin(d)
      d.auth.users[0].permissions = d.auth.users[0].permissions!.filter((k) => k !== 'tenant.audit.read')
    })
    expect(blocks()).not.toContain('home-sensitive')
  })
})

describe('with nothing wrong', () => {
  it('says so in one quiet line, lists what it checked and says nobody is near a limit', async () => {
    await open('/admin', homeClean)
    expect(cards()).toHaveLength(0)
    const quiet = q('[data-slot="attention-quiet"]')!
    expect(quiet.textContent).toContain(tc.dashboard.attention.nothing)
    // What was checked is what the caller may check: the site's kinds.
    expect(q('[data-slot="attention-checked"]')!.textContent).toContain(tc.dashboard.attention.kinds.syncFailed)
    expect(q('[data-slot="attention-checked"]')!.textContent).toContain(tc.dashboard.attention.kinds.tenantsOver)
    expect(q('[data-slot="attention-checked"]')!.textContent).not.toContain(tc.dashboard.attention.kinds.joinRequests)
    expect(q('[data-slot="marked-people"]')!.textContent).toContain(tc.dashboard.capacity.nobody)
    expect(q('[data-slot="sensitive-empty"]')!.textContent).toContain(tc.dashboard.sensitive.empty)
    expect(q('[data-slot="sensitive-empty"] a')!.getAttribute('href')).toBe('/admin/audit/audit')
    // Every meter is fine, and nothing is said to be near or over.
    expect(all('[data-slot="meter-state"]')).toHaveLength(0)
    expect(all('[data-state="attention"]')).toHaveLength(0)
  })

  it('does not claim to have checked what a role that holds one key cannot', async () => {
    await open('/admin', (d) => {
      homeClean(d)
      d.auth.users[0].permissions = ['tenant.spaces.read']
      d.auth.users[0].siteAdmin = false
    })
    const checked = q('[data-slot="attention-checked"]')!.textContent!
    expect(checked).toContain(tc.dashboard.attention.kinds.syncFailed)
    expect(checked).not.toContain(tc.dashboard.attention.kinds.mailNotSent)
  })

  it('shows the activity empty state before anything is counted, and a gap is never a zero', async () => {
    await open('/admin', (d) => {
      homeClean(d)
      const gap = d.admin.home.series.edits.map(() => null)
      d.admin.home.series.edits = gap
      d.admin.home.series.activePeople = gap
    })
    expect(q('[data-slot="activity-empty"]')!.textContent).toBe(tc.dashboard.activity.empty)
    expect(q('[data-tile="yesterday"] dd')!.textContent).toBe('—')
    expect(all('[data-chart="edits"]')).toHaveLength(0)
  })
})

describe('quiet days', () => {
  it('says 0 active yesterday, and draws the zeros, when the counting has begun and nobody was active', async () => {
    await open('/admin', (d) => {
      homeClean(d)
      const zeros = d.admin.home.series.edits.map((_, i) => (i < 7 ? null : 0))
      d.admin.home.series.edits = zeros
      d.admin.home.series.activePeople = zeros
    })
    expect(q('[data-tile="yesterday"] dd')!.textContent).toBe('0')
    expect(q('[data-tile="edits7"] dd')!.textContent).toBe('0')
    expect(q('[data-slot="activity-empty"]')).toBeNull()
    const figures = q('[data-chart="activePeople"] [data-slot="chart-figures"]')!.textContent
    expect(figures).toBe(`${tc.dashboard.chart.min}0${tc.dashboard.chart.max}0${tc.dashboard.chart.last}0`)
  })
})

describe('a card and the page it opens', () => {
  it('links "View all" and its rows only for whom holds the key of that page', async () => {
    // The count past the remote deadline is a storage counter; its list is the spaces'.
    await open('/admin', (d) => {
      homeWithProblems(d)
      d.auth.users[0].permissions = ['tenant.storage.read', 'tenant.usage.read']
      d.auth.users[0].siteAdmin = false
    })
    const past = q('[data-kind="pastDeadline"]')!
    expect(past.querySelector('[data-slot="attention-card"]')).not.toBeNull()
    expect(past.querySelector('a')).toBeNull()
    expect(past.querySelector('[data-slot="attention-compact"]')!.tagName).toBe('DIV')
    // Its usage list is theirs: the people near a limit lead to it.
    expect(q('[data-slot="marked-people"] a[data-slot="view-all"]')).not.toBeNull()
    await m!.unmount()
    await open('/admin', (d) => {
      homeWithProblems(d)
      d.auth.users[0].permissions = ['tenant.storage.read', 'tenant.spaces.read']
      d.auth.users[0].siteAdmin = false
    })
    expect(card('pastDeadline').querySelector('a[data-slot="view-all"]')!.getAttribute('href')).toBe(
      '/admin/spaces/all?filter=overdue',
    )
  })

  it('is one compact row where the cards are one column: name, count, the mark in words and an arrow, all one link', async () => {
    await open('/admin', (d) => {
      homeWithProblems(d)
      d.admin.home.problems.syncFailed = Array.from({ length: 130 }, (_, i) => ({
        tenant: 'default',
        id: `S${i}`,
        name: `Space ${i}`,
      }))
    })
    const row = q('[data-kind="syncFailed"] [data-slot="attention-compact"]')!
    expect(row.tagName).toBe('A')
    expect(row.getAttribute('href')).toBe('/admin/spaces/all?remote=error')
    expect(row.className).toContain('min-h-11')
    // Shown below the width of two columns only; the card above it.
    expect(row.className).toContain('@xl:hidden')
    expect(card('syncFailed').parentElement!.className).toContain('hidden')
    expect(card('syncFailed').parentElement!.className).toContain('@xl:block')
    expect(row.textContent).toContain(tc.dashboard.attention.kinds.syncFailed)
    expect(row.querySelector('[data-slot="compact-count"]')!.textContent).toBe('99+')
    expect(row.querySelector('.sr-only')!.textContent).toContain(tc.dashboard.attention.needsAction)
    expect(row.querySelectorAll('svg')).toHaveLength(2)
    // No samples in it.
    expect(row.querySelector('[data-slot="attention-row"]')).toBeNull()
  })
})

describe('a limit of 0', () => {
  it('is a limit: used of 0, not "no limit"', async () => {
    await open('/admin', (d) => {
      homeWithProblems(d)
      d.admin.home.clonesBudget = 0
    })
    const held = q('[data-meter="heldBytes"] [data-slot="meter-reading"]')!
    expect(held.textContent).toBe(tc.dashboard.capacity.readingOfNone(formatBytes(6.4e9), formatBytes(0)))
    expect(q('[data-meter="heldBytes"] [role="meter"]')!.getAttribute('aria-valuenow')).toBe('100')
  })
})

describe('the home is not offered', () => {
  it('to a person whose role holds only site keys (it would be empty)', async () => {
    m = await mount(routes, {
      signIn: true,
      fixtures: {
        mode: 'accounts',
        data: (d) => {
          d.auth.users[0].permissions = ['site.status.read', 'site.audit.purge', 'tenant.groups.read']
          d.auth.users[0].siteAdmin = false
        },
      },
      entries: ['/admin'],
    })
    await settle(() => document.querySelector('[data-slot="admin-layout"]') !== null, 'the console')
    expect(document.querySelector('[data-slot="home"]')).toBeNull()
    expect(m.requests.some((r) => r.url.startsWith('/api/admin/dashboard'))).toBe(false)
  })

  it('to a person who holds no key that opens it', async () => {
    m = await mount(routes, {
      signIn: true,
      fixtures: {
        mode: 'accounts',
        data: (d) => {
          d.auth.users[0].permissions = ['tenant.groups.read']
          d.auth.users[0].siteAdmin = false
        },
      },
      entries: ['/admin'],
    })
    await settle(() => document.querySelector('[data-slot="admin-layout"]') !== null, 'the console')
    expect(document.querySelector('[data-slot="home"]')).toBeNull()
    expect(m.requests.some((r) => r.url.startsWith('/api/admin/dashboard'))).toBe(false)
  })
})
