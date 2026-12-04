// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { Route, Routes } from 'react-router'
import { sharedSpace, type FixtureData } from '@/api/fixtures/data/model'
import { t } from '@/i18n'
import { torg } from '@/i18n/orgs'
import { click, installDomShims, mount, settle, type, type FxMounted } from '@/testing/harness'
import { addPerson, addTenant } from '@/testing/adminScene'
import SettingsRoute from './SettingsRoute'

// The organizations section of the settings: those the person is in, leaving one, joining those their addresses let them
// join, and making one of their own.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
  vi.unstubAllGlobals()
})

const routes = (
  <Routes>
    <Route path="/settings/:section?" element={<SettingsRoute />} />
  </Routes>
)
const panel = () => document.querySelector<HTMLElement>('[data-slot="organizations"]')
const text = () => panel()?.textContent ?? ''
const button = (label: string, within: ParentNode = document) =>
  [...within.querySelectorAll<HTMLElement>('button')].find((b) => b.textContent?.trim() === label)

// The button that does it, in the dialog (the list behind it has a button of the same name).
const confirmButton = () => document.querySelector<HTMLElement>('[data-slot="take-out"] button[type="submit"]')

const at = '2026-11-20T08:00:00Z'

function scene(d: FixtureData) {
  const org = addTenant(d, 'acme', 'Acme')
  const me = d.auth.users[0].id
  d.admin.members[org.id] = [
    { userId: me, role: 'member', via: 'invite', state: 'active', emergency: false, joined: at },
    { userId: d.auth.users[0].id + 'x', role: 'admin', via: 'created', state: 'active', emergency: false, joined: at },
  ]
  d.auth.joinable = [
    {
      tenant: { id: '01TNGAMMA', slug: 'gamma', name: 'Gamma Labs' },
      domain: 'gamma.example',
      join: 'auto',
      request: null,
    },
    {
      tenant: { id: '01TNBETAX', slug: 'beta', name: 'Beta Corp' },
      domain: 'beta.example',
      join: 'request',
      request: null,
    },
    { tenant: { id: '01TNDELTA', slug: 'delta', name: 'Delta' }, domain: 'delta.example', join: 'sso', request: null },
  ]
  d.auth.orgCreation = true
}

async function open(data: (d: FixtureData) => void = scene) {
  m = await mount(routes, { signIn: true, fixtures: { mode: 'accounts', data }, entries: ['/settings/organizations'] })
  await settle(() => panel() !== null, 'the organizations section')
}

describe('the organizations section', () => {
  it('lists where the person is, what they may join and how, and offers making one', async () => {
    await open()
    expect(text()).toContain('Acme')
    expect(text()).toContain(t.roles.member)
    expect(text()).toContain('Gamma Labs')
    expect(text()).toContain(torg.via.auto)
    expect(text()).toContain(torg.via.request)
    // A domain routed to the organization's single sign-on is joined by signing in there: no button.
    const delta = [...document.querySelectorAll('[data-slot="settings-row"]')].find((r) =>
      r.textContent?.includes('Delta'),
    )!
    expect(delta.querySelector('button')).toBeNull()
    expect(text()).toContain(torg.createHeading)
  })

  it('joins at once where the domain joins, asks where an administrator decides, and withdraws the ask', async () => {
    await open()
    const row = (name: string) =>
      [...document.querySelectorAll('[data-slot="settings-row"]')].find((r) => r.textContent?.includes(name))!
    await click(button(torg.joinNow, row('Gamma Labs'))!)
    await settle(() => text().includes('Gamma Labs') && !button(torg.joinNow), 'joined')
    // They are in it now: listed among theirs, and no longer offered.
    expect(
      [...document.querySelectorAll('[data-slot="settings-row"]')].filter((r) => r.textContent?.includes('Gamma Labs')),
    ).toHaveLength(1)
    await click(button(torg.ask, row('Beta Corp'))!)
    await settle(() => button(torg.withdraw) !== undefined, 'the request is waiting')
    expect(row('Beta Corp').textContent).not.toContain(torg.via.request)
    await click(button(torg.withdraw)!)
    await settle(() => button(torg.ask) !== undefined, 'withdrawn')
  })

  it('leaves an organization after reading what it does', async () => {
    await open()
    await click(button(torg.leave)!)
    await settle(() => document.querySelector('[data-slot="take-out-plan"]') !== null, 'the plan')
    expect(document.body.textContent).toContain(torg.leaveTitle('Acme'))
    await click(confirmButton()!)
    await settle(() => !text().includes('Acme'), 'left')
    expect(text()).toContain(torg.none)
  })

  it('asks who takes over a space only they own, and does not leave before it is named', async () => {
    await open((d) => {
      scene(d)
      const org = d.admin.tenants.find((x) => x.slug === 'acme')!
      sharedSpace(d, 'owner', 'Acme 手册').tenant = org.id
    })
    await click(button(torg.leave)!)
    await settle(() => document.querySelector('[data-slot="heir-picker"]') !== null, 'the heir picker')
    const confirm = confirmButton()!
    expect((confirm as HTMLButtonElement).disabled).toBe(true)
    expect(document.body.textContent).toContain(torg.needsHeir(true, 1))
  })

  it('offers the suggested heir chosen, and hands the space only to whom the person confirms', async () => {
    let space = ''
    let erin = ''
    await open((d) => {
      scene(d)
      const org = d.admin.tenants.find((x) => x.slug === 'acme')!
      const e = addPerson(d, 'erin')
      erin = e.id
      d.admin.members[org.id].push({
        userId: e.id,
        role: 'member',
        via: 'invite',
        state: 'active',
        emergency: false,
        joined: at,
      })
      const s = sharedSpace(d, 'owner', 'Acme 手册')
      s.tenant = org.id
      space = s.info.id
      d.area.members[space] = [
        { userId: d.auth.users[0].id, role: 'owner' },
        { userId: e.id, role: 'editor' },
      ]
    })
    await click(button(torg.leave)!)
    await settle(() => document.querySelector('[data-slot="heir-picker"]') !== null, 'the heir picker')
    const select = document.querySelector<HTMLSelectElement>('[data-slot="heir-picker"] select')!
    expect(select.value).toBe(erin)
    expect((confirmButton() as HTMLButtonElement).disabled).toBe(false)
    await click(confirmButton()!)
    await settle(() => !text().includes('Acme'), 'left')
  })

  it("tells a person whose only way in is the organization's sign-in to set a password or passkey first", async () => {
    await open((d) => {
      scene(d)
      d.auth.users[0].password = ''
      d.auth.users[0].passkeys = 0
    })
    await click(button(torg.leave)!)
    await settle(() => document.querySelector('[data-slot="take-out-plan"]') !== null, 'the plan')
    expect(document.querySelector('[data-slot="only-way-in"]')?.textContent).toContain(torg.onlyWayIn('Acme'))
  })

  it('says nothing of it to a person with a password', async () => {
    await open()
    await click(button(torg.leave)!)
    await settle(() => document.querySelector('[data-slot="take-out-plan"]') !== null, 'the plan')
    expect(document.querySelector('[data-slot="only-way-in"]')).toBeNull()
  })

  it('the last administrator is told why they cannot leave', async () => {
    await open((d) => {
      scene(d)
      const org = d.admin.tenants.find((x) => x.slug === 'acme')!
      d.admin.members[org.id][0].role = 'admin'
      d.admin.members[org.id].pop()
    })
    await click(button(torg.leave)!)
    await settle(() => document.querySelector('[data-slot="blockers"]') !== null, 'the blocker')
    expect(document.querySelector('[data-slot="blockers"]')!.textContent).toContain(torg.blockers.last_admin)
    expect((confirmButton() as HTMLButtonElement).disabled).toBe(true)
  })

  it('makes an organization of their own, with the address made from the name', async () => {
    await open()
    await type(document.querySelector<HTMLInputElement>('input[autocomplete="off"][maxlength="80"]')!, 'Ann Co')
    const slug = document.querySelector<HTMLInputElement>('input[maxlength="32"]')!
    expect(slug.value).toBe('ann-co')
    await click(button(torg.create)!)
    await settle(() => text().includes('Ann Co'), 'made')
  })
})
