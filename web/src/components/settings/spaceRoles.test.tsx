// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { Route, Routes } from 'react-router'
import { t } from '@/i18n'
import { tg } from '@/i18n/groups'
import { tp } from '@/i18n/people'
import { tr } from '@/i18n/roles'
import type { FixtureServer } from '@/api/fixtures/server'
import { addGroup, addPerson } from '@/api/fixtures/data/scenes'
import { click, installDomShims, mount, settle, type, type FxMounted } from '@/testing/harness'
import { addRole } from '@/testing/adminScene'
import SettingsRoute from './SettingsRoute'

// The role of a member and of a group of a space: the built-in roles, then the organisation's space roles; a role the
// caller may not give is listed and disabled; a member whose role is a custom one shows its name; a refusal for giving
// more than one holds says so.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
})

const TENANT = '01TNACMEXX'
const routes = (
  <Routes>
    <Route path="/settings/:section?" element={<SettingsRoute />} />
  </Routes>
)
const dialog = () => document.querySelector<HTMLElement>('[data-slot="settings-dialog"]')!
const ids = { space: '', moderator: '', manager: '', tang: '', team: '' }

// The signed-in person owns 'Team' of an organisation that has two space roles: 'Moderator' (read, edit, members) and
// 'Site keeper' (all four). `perms` is what they hold in the space.
async function openAsOwner(perms?: ('read' | 'write' | 'members' | 'manage')[], scene?: (fx: FixtureServer) => void) {
  m = await mount(routes, {
    signIn: true,
    fixtures: { mode: 'accounts' },
    entries: (fx) => {
      const space = (fx.call('POST', '/api/spaces', { name: 'Team' }).body as { id: string }).id
      ids.space = space
      const data = fx.data.spaces.find((s) => s.info.id === space)!
      data.tenant = TENANT
      if (perms) data.info.permissions = perms
      ids.moderator = addRole(fx.data, TENANT, {
        name: 'Moderator',
        scope: 'space',
        keys: ['space.read', 'space.write', 'space.members.manage'],
      }).id
      ids.manager = addRole(fx.data, TENANT, {
        name: 'Site keeper',
        scope: 'space',
        keys: ['space.read', 'space.write', 'space.members.manage', 'space.manage'],
      }).id
      const tang = addPerson(fx.data, 'tang')
      ids.tang = tang.id
      fx.data.area.members[space] = [
        { userId: fx.data.auth.users[0].id, role: 'owner' },
        { userId: tang.id, role: ids.moderator },
      ]
      ids.team = addGroup(fx.data, 'Engineering', [tang.id]).id
      fx.data.area.spaceGroups[space] = [{ groupId: ids.team, role: ids.manager }]
      scene?.(fx)
      localStorage.setItem('pb.space', space)
      return ['/settings/members']
    },
  })
  await settle(
    () => dialog()?.querySelector('select') !== null || dialog()?.textContent?.includes('名 tang') === true,
    'the members',
  )
}
const select = (label: string) => dialog().querySelector<HTMLSelectElement>(`select[aria-label="${label}"]`)!
const tangRole = () => select(t.fmt.labelled('名 tang', t.members.role))
const selected = (s: HTMLSelectElement) => s.selectedOptions[0]?.textContent
const options = (s: HTMLSelectElement) => [...s.options].map((o) => o.textContent)
const sent = () =>
  m!.requests.filter((r) => r.method !== 'GET' && r.url !== '/api/login').map((r) => `${r.method} ${r.url}`)

describe("a space's role picker", () => {
  it("lists the built-in roles, then the organisation's, and names a member's custom role", async () => {
    await openAsOwner()
    await settle(() => options(tangRole()).includes('Moderator'), 'the roles read')
    expect(options(tangRole())).toEqual([t.roles.owner, t.roles.editor, t.roles.viewer, 'Moderator', 'Site keeper'])
    const groups = [...tangRole().querySelectorAll('optgroup')].map((g) => g.label)
    expect(groups).toEqual([tr.space.builtInGroup, tr.space.customGroup])
    // The member's role is the custom one, by its name; so is the group's.
    expect(selected(tangRole())).toBe('Moderator')
    expect(selected(select(t.fmt.labelled('Engineering', tg.space.role)))).toBe('Site keeper')
    expect(m!.requests.some((r) => r.url === `/api/spaces/${ids.space}/roles`)).toBe(true)
  })

  it('lists a role the caller may not give disabled, with the reason', async () => {
    await openAsOwner(['read', 'write', 'members'])
    await settle(() => options(tangRole()).includes('Site keeper'), 'the roles read')
    const byText = (name: string) => [...tangRole().options].find((o) => o.textContent === name)!
    expect(byText(t.roles.owner).disabled).toBe(true)
    expect(byText('Site keeper').disabled).toBe(true)
    expect(byText('Site keeper').title).toBe(tr.space.notAssignable)
    expect(byText('Moderator').disabled).toBe(false)
    expect(byText(t.roles.editor).disabled).toBe(false)
  })

  it("changes a member's role to a custom one by its id", async () => {
    await openAsOwner()
    await settle(() => options(tangRole()).includes('Site keeper'), 'the roles read')
    await type(tangRole(), ids.manager)
    await settle(() => sent().some((s) => s.startsWith('PATCH')), 'the change')
    const patch = m!.requests.find((r) => r.method === 'PATCH')!
    expect(JSON.parse(patch.body!)).toEqual({ role: ids.manager })
    await settle(() => selected(tangRole()) === 'Site keeper', 'shown by its name')
  })

  it('offers the same roles when adding people, the ones that may not be given disabled', async () => {
    await openAsOwner(['read', 'write', 'members'])
    await settle(() => options(tangRole()).includes('Site keeper'), 'the roles read')
    const add = [...dialog().querySelectorAll('button')].find((b) => b.textContent?.trim() === tp.add)!
    await click(add)
    await settle(() => document.querySelector('#add-people-role') !== null, 'the add dialog')
    const role = document.querySelector<HTMLSelectElement>('#add-people-role')!
    expect(options(role)).toContain('Site keeper')
    expect([...role.options].find((o) => o.textContent === 'Site keeper')!.disabled).toBe(true)
    // It starts on the editor.
    expect(role.value).toBe('editor')
  })

  it('says what a refusal for giving more than one holds means, without the origin notice', async () => {
    await openAsOwner()
    await settle(() => options(tangRole()).includes('Site keeper'), 'the roles read')
    m!.fx.fail('PATCH', `/api/spaces/${ids.space}/members/${ids.tang}`, 403, {
      code: 'forbidden',
      reason: 'outranked',
      message: 'cannot give more than you hold',
    })
    await type(tangRole(), 'viewer')
    await settle(() => dialog().textContent!.includes(tr.space.outranked), 'the message')
    expect(document.body.textContent).not.toContain('--allow-origin')
    m!.fx.fail('PATCH', `/api/spaces/${ids.space}/members/${ids.tang}`, 403, { code: 'takeover_required' })
    await type(tangRole(), 'editor')
    await settle(() => dialog().textContent!.includes(tr.space.takeover), 'the takeover message')
  })

  it("shows a member who may not read the list the custom role's name, which the members list says", async () => {
    await openAsOwner(['read'], (fx) => {
      fx.data.area.members[ids.space] = [
        { userId: fx.data.auth.users[0].id, role: 'viewer' },
        { userId: ids.tang, role: ids.moderator },
      ]
    })
    expect(dialog().querySelector('select')).toBeNull()
    expect(m!.requests.some((r) => r.url === `/api/spaces/${ids.space}/roles`)).toBe(false)
    expect(dialog().textContent).toContain('Moderator')
    expect(dialog().textContent).not.toContain(tr.space.custom)
  })

  it('says "Custom role" for an id that no role has any more, and not what it would give', async () => {
    await openAsOwner(['read'], (fx) => {
      fx.data.area.members[ids.space] = [
        { userId: fx.data.auth.users[0].id, role: 'viewer' },
        { userId: ids.tang, role: '01JRGONE' },
      ]
    })
    expect(dialog().textContent).toContain(tr.space.unknown)
    expect(dialog().textContent).not.toContain(`${tr.space.custom} (`)
  })
})
