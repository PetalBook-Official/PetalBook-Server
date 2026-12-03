// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { Route, Routes } from 'react-router'
import { githubApp, githubInstallations, githubProvider } from '@/api/fixtures/data/connections'
import type { FixtureServer } from '@/api/fixtures/server'
import type { StorageTarget } from '@/api/types'
import { tc } from '@/i18n/console'
import { tg } from '@/i18n/github'
import { tst } from '@/i18n/storageTarget'
import { AdminGate } from '@/components/admin/AdminGate'
import { SidebarProvider } from '@/components/ui/sidebar'
import { addTenant, tenancyOn } from '@/testing/adminScene'
import { click, installDomShims, mount, settle, type FxMounted } from '@/testing/harness'

// An organisation's storage target, in its console under Storage: the installation to make repositories through, the
// prefix, the state with its reason, checking again, removing, and the earlier targets spaces are still on.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
  vi.restoreAllMocks()
})

const text = () => document.body.textContent ?? ''
const button = (label: string, root: ParentNode = document) =>
  [...root.querySelectorAll<HTMLButtonElement>('button')].find((b) => b.textContent?.trim() === label)
const alert = () => document.querySelector<HTMLElement>('[role="alertdialog"]')
const select = () => document.querySelector<HTMLSelectElement>('select')!
const prefixInput = () => document.querySelector<HTMLInputElement>('form input')!

// What changes a field of a React-controlled control: the native setter, then the event.
async function change(el: HTMLInputElement | HTMLSelectElement, value: string) {
  const proto = el instanceof HTMLSelectElement ? HTMLSelectElement.prototype : HTMLInputElement.prototype
  Object.getOwnPropertyDescriptor(proto, 'value')!.set!.call(el, value)
  await settle(() => true, 'nothing')
  el.dispatchEvent(new Event(el instanceof HTMLSelectElement ? 'change' : 'input', { bubbles: true }))
  await settle(() => el.value === value, 'the value')
}

const adminRoutes = (
  <SidebarProvider>
    <Routes>
      <Route path="/admin/*" element={<AdminGate />} />
    </Routes>
  </SidebarProvider>
)

const target = (extra: Partial<StorageTarget> = {}): StorageTarget => ({
  id: '01TARGET01',
  kind: 'github',
  app: 'site',
  installation: 5001,
  owner: 'kazuhahub',
  accountId: '50010',
  prefix: 'n-',
  state: 'ok',
  reason: '',
  checkedAt: '2026-11-27T08:00:00Z',
  spaces: 3,
  inUse: true,
  updatedBy: 'admin-id',
  updated: '2026-11-27T08:00:00Z',
  leftovers: [],
  ...extra,
})

describe("an organisation's storage target, in its console", () => {
  let tenant = ''
  async function open(scene: (d: FixtureServer['data'], tenant: string) => void = () => {}, path = 'target') {
    m = await mount(adminRoutes, {
      signIn: true,
      fixtures: {
        mode: 'accounts',
        data: (d) => {
          tenancyOn(d)
          tenant = addTenant(d, 'acme', 'Acme').id
          githubProvider(d, 'connected')
          githubApp(d)
          githubInstallations(d)
          scene(d, tenant)
        },
      },
      entries: () => [`/admin/t/${tenant}/storage/${path}`],
    })
  }

  it("is a tab of the organisation's console, after GitHub, and not of the site's", async () => {
    await open(undefined, 'manage')
    await settle(() => text().includes(tc.tabs.storage.target), 'the tab')
    expect(text().indexOf(tc.tabs.storage.github)).toBeLessThan(text().indexOf(tc.tabs.storage.target))
    await m!.unmount()
    m = await mount(adminRoutes, {
      signIn: true,
      fixtures: { mode: 'accounts', data: (d) => void tenancyOn(d) },
      entries: ['/admin/storage/manage'],
    })
    await settle(() => text().includes(tc.tabs.storage.manage), 'the site console')
    expect(text()).not.toContain(tc.tabs.storage.target)
  })

  it('has none to begin with, offers the organisation’s installations, and sets the one chosen with its prefix', async () => {
    await open()
    await settle(() => text().includes(tst.none), 'the empty state')
    // The form comes with the installations, which are read after the target is known to be none.
    await settle(() => (select()?.options.length ?? 0) > 1, 'the installations to choose from')
    // Only the installations on GitHub organisations of this organisation are offered.
    const options = [...select().options].map((o) => o.textContent)
    expect(options).toEqual([tst.installationPick, 'kazuhahub', 'petal-team'])
    expect(button(tst.save)!.disabled).toBe(true)
    await change(select(), '5001')
    await change(prefixInput(), 'Bad Prefix')
    expect(text()).toContain(tst.prefixInvalid)
    expect(button(tst.save)!.disabled).toBe(true)
    await change(prefixInput(), 'notes-')
    await click(button(tst.save))
    await settle(() => m!.requests.some((r) => r.method === 'PUT'), 'the request')
    const put = m!.requests.find((r) => r.method === 'PUT')!
    expect(put.url).toBe(`/api/admin/tenants/${tenant}/storage/target`)
    expect(JSON.parse(put.body!)).toEqual({ kind: 'github', installation: 5001, prefix: 'notes-' })
    expect(put.scope).toBe(`tenant:${tenant}`)
    await settle(() => document.querySelector('[data-slot="current-target"]') !== null, 'the target')
    const cur = document.querySelector('[data-slot="current-target"]')!
    expect(cur.textContent).toContain('kazuhahub')
    expect(cur.textContent).toContain(tst.states.ok)
    expect(cur.getAttribute('data-state')).toBe('ok')
  })

  it('says why a broken target is broken, checks it again on request, and tells the wait when it is too soon', async () => {
    await open((d, id) => {
      d.admin.storageTarget[id] = { target: target({ state: 'broken', reason: 'suspended' }), old: [] }
    })
    await settle(() => document.querySelector('[data-slot="current-target"]') !== null, 'the target')
    expect(document.querySelector('[role="alert"]')!.textContent).toContain(tst.reasons.suspended)
    await click(button(tst.check))
    await settle(() => m!.requests.some((r) => r.url.endsWith('/storage/target/check')), 'the check')
    m!.fx.fail('POST', `/api/admin/tenants/${tenant}/storage/target/check`, 429, { code: 'rate_limited' }, { times: 1 })
    await click(button(tst.check))
    await settle(() => text().includes(tst.tooSoon), 'the wait')
  })

  it('shows what the installation lacks, and a warning that comes with the answer', async () => {
    await open((d, id) => {
      d.admin.storageTarget[id] = {
        target: target({
          state: 'broken',
          reason: 'missing_permission:administration',
          warnings: ['repository_selection_selected'],
        }),
        old: [],
      }
    })
    await settle(() => document.querySelector('[data-slot="current-target"]') !== null, 'the target')
    expect(text()).toContain(tst.reasons['missing_permission:administration'])
    expect(document.querySelector('[data-slot="target-warning"]')!.textContent).toBe(
      tst.warnings.repository_selection_selected,
    )
  })

  it('removes a target with no spaces, and refuses while spaces are on it', async () => {
    await open((d, id) => {
      d.admin.storageTarget[id] = { target: target({ spaces: 2 }), old: [] }
    })
    await settle(() => document.querySelector('[data-slot="current-target"]') !== null, 'the target')
    await click(button(tst.remove))
    await settle(() => alert() !== null, 'the question')
    expect(alert()!.textContent).toContain(tst.inUse(2))
    expect(button(tst.removeConfirm, alert()!)!.disabled).toBe(true)
    await click(button(tst.cancel, alert()!))
    await m!.unmount()
    await open((d, id) => {
      d.admin.storageTarget[id] = { target: target({ spaces: 0 }), old: [] }
    })
    await settle(() => document.querySelector('[data-slot="current-target"]') !== null, 'the target')
    await click(button(tst.remove))
    await settle(() => alert() !== null, 'the question')
    await click(button(tst.removeConfirm, alert()!))
    await settle(() => m!.requests.some((r) => r.method === 'DELETE'), 'the removal')
    await settle(() => text().includes(tst.none), 'the empty state again')
  })

  it('lists the earlier targets that spaces are still on, read only', async () => {
    await open((d, id) => {
      d.admin.storageTarget[id] = {
        target: target(),
        old: [target({ id: '01TARGET00', owner: 'petal-team', inUse: false, spaces: 4, installation: 5002 })],
      }
    })
    await settle(() => document.querySelector('[data-slot="old-targets"]') !== null, 'the earlier targets')
    const old = document.querySelector('[data-target="01TARGET00"]')!
    expect(old.textContent).toContain('petal-team')
    expect(old.textContent).toContain(tst.spaces(4))
    expect(old.querySelector('button')).toBeNull()
  })

  it('lists the repositories a failed creation left, with what each was for', async () => {
    await open((d, id) => {
      d.admin.storageTarget[id] = {
        target: target({
          leftovers: [
            { fullName: 'kazuhahub/notes', role: 'content', created: '2026-11-27T08:00:00Z' },
            { fullName: 'kazuhahub/notes-assets', role: 'assets', created: '2026-11-27T08:00:00Z' },
          ],
        }),
        old: [],
      }
    })
    await settle(() => document.querySelector('[data-slot="target-leftovers"]') !== null, 'the leftovers')
    const list = document.querySelector('[data-slot="target-leftovers"]')!
    expect(list.textContent).toContain('kazuhahub/notes-assets')
    expect(list.textContent).toContain(tst.leftoverRole.assets)
    expect(text()).toContain(tst.leftovers)
    expect(list.querySelector('button')).toBeNull()
  })

  it('points to the GitHub tab when the organisation has no installation yet', async () => {
    await open((d) => {
      d.area.connections.installations = d.area.connections.installations.filter((i) => i.owner.kind !== 'organization')
    })
    await settle(() => document.querySelector('[data-slot="no-installations"]') !== null, 'the hint')
    const link = [...document.querySelectorAll('a')].find((a) => a.textContent === tst.goInstall)!
    expect(link.getAttribute('href')).toBe(`/admin/t/${tenant}/storage/github`)
  })

  it('warns when disconnecting the installation a target is made through', async () => {
    await open((d, id) => {
      d.admin.storageTarget[id] = { target: target({ spaces: 3 }), old: [] }
    }, 'github')
    await settle(() => document.querySelector('[data-installation="5001"]') !== null, 'the installation')
    await click(document.querySelector<HTMLButtonElement>('button[aria-label*="kazuhahub"]')!)
    await settle(() => document.querySelector('[data-slot="target-warning"]') !== null, 'the warning')
    expect(alert()!.querySelector('[data-slot="target-warning"]')!.textContent).toBe(tg.installs.disconnectTarget(3))
  })
})
