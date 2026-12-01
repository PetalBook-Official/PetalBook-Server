// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { Route, Routes } from 'react-router'
import { t } from '@/i18n'
import { tg } from '@/i18n/groups'
import { tp } from '@/i18n/people'
import type { FixtureServer } from '@/api/fixtures/server'
import { addGroup, addPerson, shareSpace } from '@/api/fixtures/data/scenes'
import { click, installDomShims, mount, settle, type, type FxMounted } from '@/testing/harness'
import SettingsRoute from './SettingsRoute'

// The groups of a space's members, the view of everyone who can reach it, and "My groups", against the fixture server.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
})

const tgs = tg.space
const routes = (
  <Routes>
    <Route path="/settings/:section?" element={<SettingsRoute />} />
  </Routes>
)
const dialog = () => document.querySelector<HTMLElement>('[data-slot="settings-dialog"]')!
const panelText = () => dialog()?.textContent ?? ''
const button = (label: string, root: ParentNode = dialog()) =>
  [...root.querySelectorAll('button')].find(
    (b) => b.textContent?.trim() === label || b.getAttribute('aria-label') === label,
  ) ?? null
const groupRows = () => [...dialog().querySelectorAll<HTMLElement>('[data-slot="space-groups"] > li')]
const sent = () =>
  m!.requests.filter((r) => r.method !== 'GET' && r.url !== '/api/login').map((r) => `${r.method} ${r.url}`)

// The signed-in administrator owns 'Team'; two local groups exist, 'Engineering' with tang in it.
async function openAsOwner(scene?: (fx: FixtureServer, space: string) => void) {
  m = await mount(routes, {
    signIn: true,
    fixtures: { mode: 'accounts' },
    entries: (fx) => {
      const space = (fx.call('POST', '/api/spaces', { name: 'Team' }).body as { id: string }).id
      const tang = addPerson(fx.data, 'tang')
      addGroup(fx.data, 'Engineering', [tang.id])
      addGroup(fx.data, 'Operations')
      scene?.(fx, space)
      localStorage.setItem('pb.space', space)
      return ['/settings/members']
    },
  })
  await settle(() => button(tp.add) !== null, 'the groups of the members')
}

// The add dialog is in a portal, not in the settings dialog.
// The members have an add button too; the groups' is the last.
const addGroupsButton = () =>
  [...dialog().querySelectorAll('button')].filter((b) => b.textContent?.trim() === tp.add).at(-1)
const adder = () => document.querySelector<HTMLElement>('[data-slot="dialog-content"]')

describe('the groups of a space: an owner', () => {
  it('finds groups by name, adds one with a role, and the list shows it with its people', async () => {
    await openAsOwner()
    expect(panelText()).toContain(tgs.none)
    await click(addGroupsButton())
    await settle(() => adder() !== null, 'the add dialog')
    await type(adder()!.querySelector<HTMLInputElement>('#add-people-search')!, 'eng')
    await settle(() => adder()!.querySelector('input[type="checkbox"]') !== null, 'the match')
    // Anyone may find a group by name: it is the ordinary search endpoint, not the administration's.
    expect(m!.requests.some((r) => r.url.startsWith('/api/groups?q=eng'))).toBe(true)
    await click(adder()!.querySelector('input[type="checkbox"]'))
    await type(adder()!.querySelector<HTMLSelectElement>('#add-people-role')!, 'editor')
    await click(button(tp.addSelected(1), adder()!))
    await settle(() => groupRows().length === 1, 'the group in the list')
    const post = m!.requests.find((r) => r.method === 'POST' && r.url.endsWith('/groups'))!
    expect(JSON.parse(post.body!)).toEqual({ groupId: expect.any(String), role: 'editor' })
    expect(groupRows()[0].textContent).toContain('Engineering')
    expect(groupRows()[0].textContent).toContain(tgs.people(1))
    expect(groupRows()[0].textContent).toContain(tg.sourceNames.local)
    expect(
      dialog().querySelector<HTMLSelectElement>(`select[aria-label="${t.fmt.labelled('Engineering', tgs.role)}"]`)!
        .value,
    ).toBe('editor')
    // It is marked as in already when the dialog is opened again.
    await click(addGroupsButton())
    await settle(() => adder() !== null, 'the add dialog again')
    await type(adder()!.querySelector<HTMLInputElement>('#add-people-search')!, 'eng')
    await settle(() => adder()!.textContent!.includes(tp.alreadyIn), 'the group marked')
  })

  it('asks for a group before adding, and changes a role and removes a group after asking', async () => {
    await openAsOwner((fx, space) => {
      fx.on(space)('POST', '/groups', {
        groupId: fx.data.admin.groups.find((g) => g.name === 'Engineering')!.id,
        role: 'viewer',
      })
    })
    await settle(() => groupRows().length === 1, 'the group')
    const select = dialog().querySelector<HTMLSelectElement>(
      `select[aria-label="${t.fmt.labelled('Engineering', tgs.role)}"]`,
    )!
    await type(select, 'owner')
    await settle(() => sent().some((r) => r.startsWith('PATCH') && r.includes('/groups/')), 'the change is sent')
    await click(button(t.fmt.labelled(tp.list.more, 'Engineering')))
    await settle(() => document.querySelector('[role="menuitem"]') !== null, 'the menu')
    await click([...document.querySelectorAll('[role="menuitem"]')].find((e) => e.textContent?.trim() === tgs.remove))
    await settle(() => document.querySelector('[role="alertdialog"]') !== null, 'the question')
    expect(document.querySelector('[role="alertdialog"]')!.textContent).toContain(tgs.removeHelp('Engineering'))
    await click(
      [...document.querySelectorAll('[role="alertdialog"] button')].find((b) => b.textContent === tgs.removeConfirm),
    )
    await settle(() => groupRows().length === 0, 'the group is out')
    expect(sent().at(-1)).toMatch(/^DELETE \/api\/spaces\/.+\/groups\/.+$/)
  })

  it('shows everyone who can reach the space with how, and filters them', async () => {
    await openAsOwner((fx, space) => {
      fx.on(space)('POST', '/groups', {
        groupId: fx.data.admin.groups.find((g) => g.name === 'Engineering')!.id,
        role: 'editor',
      })
    })
    // Not loaded until asked for.
    expect(m!.requests.some((r) => r.url.includes('/members/effective'))).toBe(false)
    await click(button(tgs.effectiveShow))
    await settle(() => dialog().querySelectorAll('[data-slot="effective-members"] > li').length === 2, 'both people')
    const rows = [...dialog().querySelectorAll('[data-slot="effective-members"] > li')].map(
      (li) => li.textContent ?? '',
    )
    const tang = rows.find((r) => r.includes('名 tang'))!
    expect(tang).toContain(`${tgs.direct}: ${tgs.noDirect}`)
    expect(tang).toContain(`${tgs.viaLabel}: Engineering (${t.roles.editor})`)
    expect(tang).toContain(t.roles.editor)
    await type(dialog().querySelector<HTMLInputElement>(`input[aria-label="${tgs.effectiveSearch}"]`)!, 'tan')
    await settle(() => dialog().querySelectorAll('[data-slot="effective-members"] > li').length === 1, 'filtered')
  })

  it('marks a member who is also in a group, with the role the two give together', async () => {
    await openAsOwner((fx, space) => {
      fx.on(space)('POST', '/members', { username: 'tang', role: 'viewer' })
      fx.on(space)('POST', '/groups', {
        groupId: fx.data.admin.groups.find((g) => g.name === 'Engineering')!.id,
        role: 'editor',
      })
    })
    await settle(() => panelText().includes(tgs.viaGroups), 'the mark')
    expect(panelText()).toContain(tgs.effective(t.roles.editor))
  })
})

describe('the groups of a space: without the members permission', () => {
  it('a viewer sees the groups, and cannot change or add any', async () => {
    m = await mount(routes, {
      signIn: true,
      fixtures: { mode: 'accounts' },
      entries: (fx) => {
        const { space } = shareSpace(fx, 'viewer')
        const g = addGroup(fx.data, 'Engineering', [], 'synced').id
        fx.on(space)('POST', '/groups', { groupId: g, role: 'editor' })
        localStorage.setItem('pb.space', space)
        return ['/settings/members']
      },
    })
    await settle(() => groupRows().length === 1, 'the group')
    expect(groupRows()[0].textContent).toContain(tg.sourceNames.synced)
    expect(groupRows()[0].querySelector('select')).toBeNull()
    expect(dialog().querySelector('#space-group-search')).toBeNull()
    expect(button(t.fmt.labelled(tgs.remove, 'Engineering'))).toBeNull()
  })

  it('a personal space has no groups', async () => {
    m = await mount(routes, { signIn: true, fixtures: { mode: 'accounts' }, entries: ['/settings/members'] })
    await settle(() => panelText().includes(t.members.personalNote), 'the personal space')
    // (the navigation names the section of organizations, which holds the same character)
    expect(dialog().querySelector('[data-slot="space-groups"]')).toBeNull()
    expect([...dialog().querySelectorAll('h3')].map((h) => h.textContent)).not.toContain(tgs.title)
  })
})

describe('my groups', () => {
  it('lists the groups the person is in, by name and kind', async () => {
    m = await mount(routes, {
      signIn: true,
      fixtures: { mode: 'accounts' },
      entries: (fx) => {
        addGroup(fx.data, 'Engineering', [fx.data.auth.users[0].id])
        return ['/settings/profile']
      },
    })
    await settle(() => dialog()?.querySelector('[data-slot="my-groups"]') !== null, 'the groups')
    expect(dialog().querySelector('[data-slot="my-groups"]')!.textContent).toBe(
      `Engineering · ${tg.account.source.local}`,
    )
  })

  it('says so when there are none', async () => {
    m = await mount(routes, { signIn: true, fixtures: { mode: 'accounts' }, entries: ['/settings/profile'] })
    await settle(() => panelText().includes(tg.account.none), 'the note')
  })
})
