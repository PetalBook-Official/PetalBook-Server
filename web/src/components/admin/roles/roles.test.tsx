// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { Route, Routes } from 'react-router'
import { reverifyData } from '@/api/fixtures/routes/reverify'
import type { FixtureData } from '@/api/fixtures/data/model'
import { SidebarProvider } from '@/components/ui/sidebar'
import { t } from '@/i18n'
import { tc } from '@/i18n/console'
import { tr } from '@/i18n/roles'
import { tr as trv } from '@/i18n/reverify'
import { featureLabel } from '@/lib/roleKeys'
import { click, installDomShims, locationText, mount, settle, type, type FxMounted } from '@/testing/harness'
import {
  addGroup,
  addPerson,
  addRole,
  addSpace,
  addTenant,
  asTenantAdmin,
  setSite,
  tenancyOn,
} from '@/testing/adminScene'
import { AdminGate } from '../AdminGate'

// The organisation's Roles page: the lists of both levels, the editor, who holds a role, deleting with a replacement, the
// roles of a person and of a group, and the step-up the writes ask for.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
})

const ids = { tenant: '', bob: '', ann: '', team: '', space: '', auditors: '', moderator: '', helpers: '' }
async function open(path = 'roles', more?: (d: FixtureData) => void) {
  m = await mount(
    <SidebarProvider>
      <Routes>
        <Route path="/admin/*" element={<AdminGate />} />
      </Routes>
    </SidebarProvider>,
    {
      signIn: true,
      fixtures: {
        mode: 'accounts',
        empty: true,
        data: (d) => {
          tenancyOn(d)
          ids.tenant = addTenant(d, 'acme', 'Acme').id
          const bob = addPerson(d, 'bob')
          const ann = addPerson(d, 'ann')
          ids.bob = bob.id
          ids.ann = ann.id
          const at = (userId: string) => ({
            userId,
            role: 'member' as const,
            via: 'invite',
            state: 'active' as const,
            emergency: false,
            joined: '2026-01-01T00:00:00Z',
          })
          d.admin.members[ids.tenant] = [at(bob.id), at(ann.id)]
          ids.team = addGroup(d, 'Team').id
          ids.auditors = addRole(d, ids.tenant, {
            name: 'Auditors',
            description: 'Reads the log',
            keys: ['tenant.audit.read', 'tenant.users.read'],
            people: [bob.id],
          }).id
          ids.moderator = addRole(d, ids.tenant, {
            name: 'Moderator',
            scope: 'space',
            keys: ['space.read', 'space.write', 'space.members.manage'],
          }).id
          const wiki = addSpace(d, 'Wiki')
          wiki.tenant = ids.tenant
          ids.space = wiki.info.id
          d.area.members[wiki.info.id] = [{ userId: ann.id, role: ids.moderator }]
          more?.(d)
        },
      },
      entries: () => [`/admin/t/${ids.tenant}/${path}`],
    },
  )
}
const text = () => document.body.textContent ?? ''
const dialogs = () => [...document.querySelectorAll<HTMLElement>('[role="dialog"]')]
const top = () => dialogs().at(-1)!
const button = (label: string, root: ParentNode = document) =>
  [...root.querySelectorAll('button')].find(
    (b) => b.textContent?.trim() === label || b.getAttribute('aria-label') === label,
  ) ?? null
const navLabels = () => [...document.querySelectorAll('nav a')].map((a) => a.textContent?.trim())
const row = (id: string) => document.querySelector<HTMLElement>(`[data-role="${id}"]`)
const sent = () =>
  m!.requests.filter((r) => r.method !== 'GET' && r.url !== '/api/login').map((r) => `${r.method} ${r.url}`)
const menuItem = (label: string) =>
  [...document.querySelectorAll('[role="menuitem"]')].find((i) => i.textContent?.includes(label))
const base = () => `/api/admin/tenants/${ids.tenant}/roles`
const tabs = () => [...top().querySelectorAll<HTMLElement>('[role="tab"]')]
const tab = (label: string) => tabs().find((b) => b.textContent?.trim() === label) ?? null
const footerButtons = () =>
  [...top().querySelectorAll('[data-slot="dialog-footer"] button')].map((b) => b.textContent?.trim())
const keyBox = (key: string) => top().querySelector<HTMLInputElement>(`input[data-key="${key}"]`)

describe('the Roles page: the lists', () => {
  it('has an entry in the navigation and lists both levels, built-in roles first', async () => {
    await open()
    await settle(() => row(ids.auditors) !== null, 'the roles')
    expect(navLabels()).toContain(tc.sections.roles)
    const org = document.querySelector('[data-slot="roles-tenant"]')!
    const space = document.querySelector('[data-slot="roles-space"]')!
    // The built-in ones are listed first, read only, with what they hold.
    expect([...org.querySelectorAll('[data-builtin]')].map((e) => e.getAttribute('data-builtin'))).toEqual([
      'admin',
      'member',
      'viewer',
    ])
    expect([...space.querySelectorAll('[data-builtin]')].map((e) => e.getAttribute('data-builtin'))).toEqual([
      'owner',
      'editor',
      'viewer',
    ])
    expect(org.querySelector('[data-builtin]')!.compareDocumentPosition(row(ids.auditors)!)).toBe(
      Node.DOCUMENT_POSITION_FOLLOWING,
    )
    expect(org.querySelectorAll('[data-builtin] button, [data-builtin] [role="menu"]').length).toBe(0)
    // The custom ones carry their holders: an organisation role by people and groups, a space role by space.
    expect(row(ids.auditors)!.textContent).toContain('Auditors')
    expect(row(ids.auditors)!.textContent).toContain(tr.heldBy(1, 0))
    expect(row(ids.moderator)!.textContent).toContain(tr.spaceHolders(1, 0, 1))
    expect(org.contains(row(ids.moderator))).toBe(false)
    expect(space.contains(row(ids.moderator))).toBe(true)
  })

  it('has no entry while the capability is off, and a link to the page goes to the people', async () => {
    await open('roles', (d) => setSite(d, 'features.customRoles', false))
    await settle(() => locationText() === `/admin/t/${ids.tenant}/users`, 'sent to the people')
    expect(navLabels()).not.toContain(tc.sections.roles)
  })

  it('has no entry for someone who may not read people, and reads only for one who may not manage roles', async () => {
    await open('roles', (d) => {
      asTenantAdmin(d)
      d.admin.scopeTenants.push(ids.tenant)
      d.admin.scopeKeys[ids.tenant] = ['tenant.settings.read', 'tenant.groups.read']
    })
    await settle(() => locationText() === `/admin/t/${ids.tenant}/users`, 'sent away')
    expect(navLabels()).not.toContain(tc.sections.roles)
    await m!.unmount()
    await open('roles', (d) => {
      asTenantAdmin(d)
      d.admin.scopeTenants.push(ids.tenant)
      d.admin.scopeKeys[ids.tenant] = ['tenant.settings.read', 'tenant.users.read']
    })
    await settle(() => row(ids.auditors) !== null, 'the roles')
    expect(navLabels()).toContain(tc.sections.roles)
    expect(text()).toContain(tr.readOnlyNote)
    expect(button(tr.createOrg)).toBeNull()
    expect(button(tr.createSpace)).toBeNull()
    // Opening a role shows it and nothing to change.
    await click(button(t.fmt.labelled(tr.open, 'Auditors')))
    await settle(() => dialogs().length > 0, 'the dialog')
    expect(top().querySelector('button[type="submit"]')).toBeNull()
    expect(keyBox('tenant.audit.read')!.disabled).toBe(true)
  })

  it('lays out as narrow rows with the long name cut, touch-sized buttons and one column of keys on a phone', async () => {
    await open('roles', (d) => addRole(d, ids.tenant, { name: 'A very long role name '.repeat(8) }))
    await settle(() => row(ids.auditors) !== null, 'the roles')
    const r = row(ids.auditors)!
    expect(r.className).toContain('flex-wrap')
    expect(r.querySelector('.truncate')).not.toBeNull()
    for (const b of document.querySelectorAll<HTMLElement>('[data-slot="roles-tenant-create"], [data-role] button'))
      expect(b.className).toMatch(/\bh-10\b|\bsize-10\b/)
    await click(button(tr.createOrg))
    await settle(() => dialogs().length > 0, 'the editor')
    // One column below the dialog's own width, two beyond it: the container decides, not the viewport.
    const list = top().querySelector('[data-area] ul')!
    expect(list.className).toContain('grid-cols-1')
    expect(list.className).toContain('@lg/dialog:grid-cols-2')
  })
})

describe('the role editor', () => {
  it('offers the keys a custom role may hold, by area with their words, and never the administrator-only ones', async () => {
    await open()
    await settle(() => button(tr.createOrg) !== null, 'the page')
    await click(button(tr.createOrg))
    await settle(() => dialogs().length > 0, 'the editor')
    for (const k of ['tenant.roles.manage', 'tenant.signin.manage', 'tenant.mail.manage', 'tenant.domains.manage'])
      expect(keyBox(k)).toBeNull()
    expect(keyBox('tenant.audit.read')).not.toBeNull()
    expect(top().textContent).toContain(tr.keyText['tenant.audit.read'])
    expect(top().textContent).toContain(tr.editor.areas.people)
    expect(top().querySelectorAll('[data-area]').length).toBeGreaterThanOrEqual(5)
  })

  it('shows a key behind a capability the organisation lacks disabled, with the reason', async () => {
    await open('roles', (d) => setSite(d, 'features.ownCaptcha', false))
    await settle(() => button(tr.createOrg) !== null, 'the page')
    await click(button(tr.createOrg))
    await settle(() => keyBox('tenant.captcha.manage') !== null, 'the checklist')
    await settle(() => keyBox('tenant.captcha.manage')!.disabled, 'the key disabled')
    expect(top().textContent).toContain(tr.editor.needs(featureLabel('features.ownCaptcha')))
    expect(keyBox('tenant.audit.read')!.disabled).toBe(false)
  })

  it('checks the name before asking, and tells what the server refuses in place', async () => {
    await open()
    await settle(() => button(tr.createOrg) !== null, 'the page')
    await click(button(tr.createOrg))
    await settle(() => dialogs().length > 0, 'the editor')
    const submit = () => click(top().querySelector('button[type="submit"]'))
    await submit()
    await settle(() => top().textContent!.includes(tr.editor.nameRequired), 'the name asked for')
    expect(sent()).toEqual([])
    const name = top().querySelector<HTMLInputElement>('input')!
    await type(name, 'x'.repeat(65))
    await submit()
    await settle(() => top().textContent!.includes(tr.editor.nameTooLong(64)), 'the length')
    expect(sent()).toEqual([])
    // A name the organisation has, whatever the case: the server's own text, at the name.
    await type(name, 'AUDITORS')
    await submit()
    await settle(() => sent().length === 1, 'the request')
    await settle(() => top().querySelector('[id$="-error"]') !== null, 'the refusal')
    expect(top().querySelector('[id$="-error"]')!.textContent).toBe(
      (await import('@/i18n/apiErrors')).apiErrorText('role_exists', {}, '') ?? '',
    )
    // A reserved name is refused as not a role it may make.
    await type(name, 'admin')
    await submit()
    await settle(
      () => top().querySelector('[id$="-error"]')?.textContent?.includes('admin') !== true && sent().length === 2,
      'the second refusal',
    )
    expect(top().querySelector('[id$="-error"]')!.textContent).toBe(
      (await import('@/i18n/apiErrors')).apiErrorText('invalid_role', {}, '') ?? '',
    )
    expect(dialogs().length).toBe(1)
  })

  it('tells the limit and the rule that nobody gives more than they hold, in the dialog', async () => {
    await open()
    await settle(() => button(tr.createOrg) !== null, 'the page')
    await click(button(tr.createOrg))
    await settle(() => dialogs().length > 0, 'the editor')
    await type(top().querySelector<HTMLInputElement>('input')!, 'Fresh')
    m!.fx.fail('POST', base(), 409, { code: 'role_limit' })
    await click(top().querySelector('button[type="submit"]'))
    await settle(() => top().querySelector('[role="alert"]') !== null, 'the limit')
    expect(top().querySelector('[role="alert"]')!.textContent).not.toBe('')
    m!.fx.fail('POST', base(), 403, { code: 'forbidden', reason: 'outranked' })
    await click(top().querySelector('button[type="submit"]'))
    await settle(() => top().textContent!.includes(tr.errors.outranked), 'outranked')
  })

  it('makes an organisation role with the ticked keys, and a space role with reading always on', async () => {
    await open()
    await settle(() => button(tr.createOrg) !== null, 'the page')
    await click(button(tr.createOrg))
    await settle(() => keyBox('tenant.groups.read') !== null, 'the editor')
    await type(top().querySelector<HTMLInputElement>('input')!, 'Group readers')
    await click(keyBox('tenant.groups.read'))
    await click(top().querySelector('button[type="submit"]'))
    await settle(() => sent().includes(`POST ${base()}`), 'the role made')
    expect(JSON.parse(m!.requests.find((r) => r.method === 'POST' && r.url === base())!.body!)).toMatchObject({
      scope: 'tenant',
      name: 'Group readers',
      keys: ['tenant.groups.read'],
    })
    await settle(() => dialogs().length === 0 && text().includes('Group readers'), 'the role listed')
    await click(button(tr.createSpace))
    await settle(() => dialogs().length > 0, 'the space editor')
    expect(top().querySelectorAll('input[data-key]').length).toBe(4)
    expect(keyBox('space.read')!.checked).toBe(true)
    expect(keyBox('space.read')!.disabled).toBe(true)
    expect(top().textContent).toContain(tr.editor.always)
    await type(top().querySelector<HTMLInputElement>('input')!, 'Writers')
    await click(keyBox('space.write'))
    await click(top().querySelector('button[type="submit"]'))
    await settle(
      () => m!.requests.filter((r) => r.method === 'POST' && r.url === base()).length === 2,
      'the second role',
    )
    expect(JSON.parse(m!.requests.filter((r) => r.method === 'POST' && r.url === base())[1].body!)).toMatchObject({
      scope: 'space',
      keys: ['space.read', 'space.write'],
    })
  })

  it('tells, in its own words, that a space role in use is not given the management of a space', async () => {
    await open()
    await settle(() => row(ids.moderator) !== null, 'the roles')
    await click(button(t.fmt.labelled(tr.edit, 'Moderator')))
    await settle(() => dialogs().length > 0, 'the editor')
    await click(keyBox('space.manage'))
    await click(top().querySelector('button[type="submit"]'))
    await settle(() => sent().includes(`PATCH ${base()}/${ids.moderator}`), 'the change asked for')
    await settle(() => top().querySelector('[role="alert"]') !== null, 'the refusal')
    expect(top().querySelector('[role="alert"]')!.textContent).toBe(tr.errors.spaceRoleInUse)
    // The editor stays open with what was ticked.
    expect(dialogs().length).toBe(1)
    expect(keyBox('space.manage')!.checked).toBe(true)
  })

  it('changes a role and keeps what the role holds ticked', async () => {
    await open()
    await settle(() => row(ids.auditors) !== null, 'the roles')
    await click(button(t.fmt.labelled(tr.edit, 'Auditors')))
    await settle(() => dialogs().length > 0, 'the editor')
    expect(keyBox('tenant.audit.read')!.checked).toBe(true)
    expect(keyBox('tenant.users.read')!.checked).toBe(true)
    expect(keyBox('tenant.users.manage')!.checked).toBe(false)
    await click(keyBox('tenant.users.read'))
    await click(top().querySelector('button[type="submit"]'))
    await settle(() => sent().includes(`PATCH ${base()}/${ids.auditors}`), 'the role changed')
    expect(JSON.parse(m!.requests.find((r) => r.method === 'PATCH')!.body!).keys).toEqual(['tenant.audit.read'])
  })
})

describe('the tabs of the role editor', () => {
  const openRole = async (name: string, id: () => string, more?: (d: FixtureData) => void) => {
    await open('roles', more)
    await settle(() => row(id()) !== null, 'the roles')
    await click(button(t.fmt.labelled(tr.edit, name)))
    await settle(() => dialogs().length > 0, 'the editor')
  }

  it('has tabs for an organisation role that exists, and none for a new one or a space role', async () => {
    await openRole('Auditors', () => ids.auditors)
    expect(tabs().map((b) => b.textContent?.trim())).toEqual([tr.editor.tabRole, tr.editor.tabHolders(1)])
    expect(tabs()[0].getAttribute('aria-selected')).toBe('true')
    // Each tab names its panel and the panel the tab.
    for (const b of tabs()) {
      const panel = document.getElementById(b.getAttribute('aria-controls')!)!
      expect(panel.getAttribute('role')).toBe('tabpanel')
      expect(panel.getAttribute('aria-labelledby')).toBe(b.id)
    }
    await click(button(tr.editor.cancel, top()))
    await settle(() => dialogs().length === 0, 'closed')
    await click(button(tr.createOrg))
    await settle(() => dialogs().length > 0, 'the new role')
    expect(tabs().length).toBe(0)
    await click(button(tr.editor.cancel, top()))
    await settle(() => dialogs().length === 0, 'closed')
    await click(button(t.fmt.labelled(tr.edit, 'Moderator')))
    await settle(() => dialogs().length > 0, 'the space role')
    expect(tabs().length).toBe(0)
  })

  it('carries the number of holders in the label and follows a role taken back', async () => {
    await openRole('Auditors', () => ids.auditors)
    expect(tab(tr.editor.tabHolders(1))).not.toBeNull()
    await click(tab(tr.editor.tabHolders(1)))
    await settle(() => top().querySelector(`[data-holder="${ids.bob}"]`) !== null, 'the holders')
    await click(top().querySelector(`[data-holder="${ids.bob}"] button`))
    await settle(() => menuItem(tr.holders.remove) !== undefined, 'the menu')
    await click(menuItem(tr.holders.remove))
    await settle(() => tab(tr.editor.tabHolders(0)) !== null, 'the label following')
  })

  it('keeps what was typed on the first tab while the holders are looked at', async () => {
    await openRole('Auditors', () => ids.auditors)
    const name = () => top().querySelector<HTMLInputElement>('input[type="text"], input:not([type])')!
    await type(name(), 'Auditors and more')
    await click(keyBox('tenant.users.read'))
    await click(tab(tr.editor.tabHolders(1)))
    await settle(() => tabs()[1].getAttribute('aria-selected') === 'true', 'the holders tab')
    expect(document.getElementById(tabs()[0].getAttribute('aria-controls')!)!.hidden).toBe(true)
    await click(tab(tr.editor.tabRole))
    expect(name().value).toBe('Auditors and more')
    expect(keyBox('tenant.users.read')!.checked).toBe(false)
  })

  it('has no Delete in the footer: Cancel and Save on the role, a single Close on the holders', async () => {
    await openRole('Auditors', () => ids.auditors)
    expect(footerButtons()).toEqual([tr.editor.cancel, tr.editor.save])
    await click(tab(tr.editor.tabHolders(1)))
    await settle(() => tabs()[1].getAttribute('aria-selected') === 'true', 'the holders tab')
    expect(footerButtons()).toEqual([tr.editor.close])
    await click(button(tr.editor.close, top()))
    await settle(() => dialogs().length === 0, 'closed')
  })

  it('opens on the holders from the menu of the row, for an organisation role only', async () => {
    await open()
    await settle(() => row(ids.auditors) !== null, 'the roles')
    await click(button(t.fmt.labelled(tr.more, 'Moderator')))
    await settle(() => menuItem(tr.edit) !== undefined, 'the menu of the space role')
    expect(menuItem(tr.holders.title)).toBeUndefined()
    expect(menuItem(tr.delete)).not.toBeUndefined()
    await click(menuItem(tr.edit))
    await settle(() => dialogs().length > 0, 'the editor')
    await click(button(tr.editor.cancel, top()))
    await settle(() => dialogs().length === 0, 'closed')
    await click(button(t.fmt.labelled(tr.more, 'Auditors')))
    await settle(() => menuItem(tr.holders.title) !== undefined, 'the menu')
    await click(menuItem(tr.holders.title))
    await settle(() => dialogs().length > 0, 'the editor')
    expect(tabs()[1].getAttribute('aria-selected')).toBe('true')
    await settle(() => top().querySelector('[data-slot="role-holders-section"]') !== null, 'the holders')
  })

  it('asks about deleting from the end of the role tab', async () => {
    await openRole('Auditors', () => ids.auditors)
    const section = top().querySelector('[data-slot="role-delete"]')!
    expect(section.textContent).toContain(tr.editor.deleteHelp)
    expect(top().querySelector('[data-slot="dialog-footer"]')!.contains(section)).toBe(false)
    await click(button(tr.editor.deleteRole, section))
    await settle(() => dialogs().length === 2, 'the question')
    expect(top().textContent).toContain(tr.del.title('Auditors'))
  })

  it('shows a viewer who may not manage roles neither way of deleting', async () => {
    await open('roles', (d) => {
      asTenantAdmin(d)
      d.admin.scopeTenants.push(ids.tenant)
      d.admin.scopeKeys[ids.tenant] = ['tenant.settings.read', 'tenant.users.read']
    })
    await settle(() => row(ids.auditors) !== null, 'the roles')
    expect(button(t.fmt.labelled(tr.more, 'Auditors'))).toBeNull()
    await click(button(t.fmt.labelled(tr.open, 'Auditors')))
    await settle(() => dialogs().length > 0, 'the dialog')
    expect(button(tr.editor.deleteRole, top())).toBeNull()
    expect(top().querySelector('[data-slot="role-delete"]')).toBeNull()
    expect(footerButtons()).toEqual([tr.editor.close])
    await click(tab(tr.editor.tabHolders(1)))
    await settle(() => tabs()[1].getAttribute('aria-selected') === 'true', 'the holders tab')
    expect(footerButtons()).toEqual([tr.editor.close])
  })
})

describe('who holds a role', () => {
  const holders = () => top().querySelector('[data-slot="role-holders-section"]')!
  async function openAuditors() {
    await open()
    await settle(() => row(ids.auditors) !== null, 'the roles')
    await click(button(t.fmt.labelled(tr.edit, 'Auditors')))
    await click(tab(tr.editor.tabHolders(1)))
    await settle(() => holders().querySelector('[data-holders="user"] [data-holder]') !== null, 'the holders')
  }

  it('lists the people and groups and takes a holder back', async () => {
    await openAuditors()
    expect(holders().querySelector(`[data-holder="${ids.bob}"]`)!.textContent).toContain('bob')
    expect(holders().querySelector('[data-holders="group"]')!.textContent).toContain(tr.holders.noGroups)
    await click(holders().querySelector(`[data-holder="${ids.bob}"] button`))
    await settle(() => menuItem(tr.holders.remove) !== undefined, 'the menu')
    await click(menuItem(tr.holders.remove))
    await settle(() => sent().includes(`DELETE ${base()}/${ids.auditors}/holders/user/${ids.bob}`), 'taken back')
    await settle(() => holders().querySelector(`[data-holder="${ids.bob}"]`) === null, 'gone from the list')
  })

  it('adds people found by search, and marks those who hold it already', async () => {
    await openAuditors()
    await click(button(tr.holders.add, holders().querySelector('[data-holders="user"]')!))
    await settle(() => dialogs().length === 2, 'the picker')
    const picker = () => top().querySelector('[data-slot="holder-picker"]')!
    await type(picker().querySelector<HTMLInputElement>('input[type="search"]')!, 'b')
    await settle(() => picker().querySelector('input[type="checkbox"]') !== null, 'a match')
    expect(picker().textContent).toContain(tr.holders.alreadyHolds)
    expect(picker().querySelector<HTMLInputElement>('input[type="checkbox"]')!.disabled).toBe(true)
    await type(picker().querySelector<HTMLInputElement>('input[type="search"]')!, 'ann')
    await settle(() => picker().textContent!.includes('ann') && !picker().textContent!.includes('bob'), 'ann only')
    await click(picker().querySelector('input[type="checkbox"]'))
    await click(button(tr.holders.addSelected(1), top()))
    await settle(() => sent().includes(`PUT ${base()}/${ids.auditors}/holders/user/${ids.ann}`), 'given')
    await settle(() => dialogs().length === 1, 'the picker closed')
    await settle(() => holders().querySelector(`[data-holder="${ids.ann}"]`) !== null, 'ann listed')
  })

  it('adds a group', async () => {
    await openAuditors()
    await click(button(tr.holders.add, holders().querySelector('[data-holders="group"]')!))
    await settle(() => dialogs().length === 2, 'the picker')
    await type(top().querySelector<HTMLInputElement>('input[type="search"]')!, 'tea')
    await settle(() => top().querySelector('input[type="checkbox"]') !== null, 'the group')
    await click(top().querySelector('input[type="checkbox"]'))
    await click(button(tr.holders.addSelected(1), top()))
    await settle(() => sent().includes(`PUT ${base()}/${ids.auditors}/holders/group/${ids.team}`), 'given')
  })
})

describe('deleting a role', () => {
  it('asks, with how many hold it, and deletes', async () => {
    await open()
    await settle(() => row(ids.auditors) !== null, 'the roles')
    await click(button(t.fmt.labelled(tr.more, 'Auditors')))
    await settle(() => menuItem(tr.delete) !== undefined, 'the menu')
    await click(menuItem(tr.delete))
    await settle(() => dialogs().length > 0, 'the question')
    expect(top().textContent).toContain(tr.del.title('Auditors'))
    expect(top().textContent).toContain(tr.del.help(1, 0))
    expect(top().querySelector('select')).toBeNull()
    await click(button(tr.del.confirm, top()))
    await settle(() => sent().includes(`DELETE ${base()}/${ids.auditors}`), 'deleted')
    await settle(() => row(ids.auditors) === null, 'gone')
  })

  it('needs the choice of a replacement for a space role that is held, and sends it', async () => {
    await open()
    await settle(() => row(ids.moderator) !== null, 'the roles')
    await click(button(t.fmt.labelled(tr.more, 'Moderator')))
    await settle(() => menuItem(tr.delete) !== undefined, 'the menu')
    await click(menuItem(tr.delete))
    await settle(() => dialogs().length > 0, 'the question')
    expect(top().textContent).toContain(tr.del.spaceHelp(1, 0, 1))
    const confirm = () => button(tr.del.confirm, top())!
    expect(confirm().disabled).toBe(true)
    await type(top().querySelector<HTMLSelectElement>('select')!, 'viewer')
    expect(confirm().disabled).toBe(false)
    await click(confirm())
    await settle(() => sent().includes(`DELETE ${base()}/${ids.moderator}?replaceWith=viewer`), 'deleted with it')
    // The member who held it now holds the built-in role.
    expect(m!.fx.data.area.members[ids.space][0].role).toBe('viewer')
  })

  it('asks for the replacement when the server says the role is held after all', async () => {
    await open('roles', (d) => addRole(d, ids.tenant, { name: 'Unheld', scope: 'space' }))
    await settle(() => text().includes('Unheld'), 'the roles')
    await click(button(t.fmt.labelled(tr.more, 'Unheld')))
    await settle(() => menuItem(tr.delete) !== undefined, 'the menu')
    await click(menuItem(tr.delete))
    await settle(() => dialogs().length > 0, 'the question')
    const roleId = m!.fx.data.admin.roles[ids.tenant].find((r) => r.name === 'Unheld')!.id
    m!.fx.fail('DELETE', `${base()}/${roleId}`, 409, { code: 'role_in_use', members: 2, groups: 1, spaces: 1 })
    await click(button(tr.del.confirm, top()))
    await settle(() => top().querySelector('select') !== null, 'the choice')
    expect(top().textContent).toContain(tr.del.spaceHelp(2, 1, 1))
    expect(button(tr.del.confirm, top())!.disabled).toBe(true)
  })
})

describe('the roles of a person and of a group', () => {
  it("lists a member's roles from the members page, gives one and takes one back", async () => {
    await open('users')
    await settle(() => document.querySelector(`[data-member="${ids.bob}"]`) !== null, 'the members')
    await click(document.querySelector(`[data-member="${ids.bob}"] button[aria-label*="${tc.members.more}"]`))
    await settle(() => menuItem(tr.subject.manage) !== undefined, 'the menu')
    await click(menuItem(tr.subject.manage))
    await settle(() => top().querySelector(`[data-role="${ids.auditors}"]`) !== null, "bob's role")
    // Only the organisation roles are offered to add, and not the one held.
    const select = () => top().querySelector<HTMLSelectElement>('select')
    expect(select()).toBeNull()
    expect(top().textContent).toContain(tr.subject.noneLeft)
    await click(top().querySelector(`[data-role="${ids.auditors}"] button`))
    await settle(() => menuItem(tr.subject.remove) !== undefined, 'the menu')
    await click(menuItem(tr.subject.remove))
    await settle(() => sent().includes(`DELETE ${base()}/${ids.auditors}/holders/user/${ids.bob}`), 'taken back')
    await settle(() => select() !== null, 'the role offered again')
    await type(select()!, ids.auditors)
    await click(button(tr.subject.confirm, top()))
    await settle(() => sent().includes(`PUT ${base()}/${ids.auditors}/holders/user/${ids.bob}`), 'given again')
  })

  it("reads a person's roles in one request, and shows what a group gives read only", async () => {
    await open('users', (d) => {
      const g = d.admin.groups.find((x) => x.id === ids.team)!
      g.members.push(ids.bob)
      addRole(d, ids.tenant, { name: 'Team lead', keys: ['tenant.groups.manage'], groups: [g.id] })
    })
    await settle(() => document.querySelector(`[data-member="${ids.bob}"]`) !== null, 'the members')
    await click(document.querySelector(`[data-member="${ids.bob}"] button[aria-label*="${tc.members.more}"]`))
    await settle(() => menuItem(tr.subject.manage) !== undefined, 'the menu')
    await click(menuItem(tr.subject.manage))
    await settle(() => top().querySelectorAll('[data-slot="subject-roles"] [data-role]').length === 2, 'both roles')
    const row = (name: string) =>
      [...top().querySelectorAll('[data-slot="subject-roles"] [data-role]')].find((r) => r.textContent?.includes(name))!
    // Theirs can be taken back; the group's is shown with where it comes from, and is the group's to take back.
    expect(row('Auditors').querySelector('button')).not.toBeNull()
    expect(row('Auditors').querySelector('[data-via-groups]')).toBeNull()
    expect(row('Team lead').querySelector('button')).toBeNull()
    expect(row('Team lead').textContent).toContain(tr.subject.viaGroup('Team'))
    // One read of the person's roles beside the list; none of the roles is read for its holders.
    const gets = m!.requests.filter((r) => r.method === 'GET').map((r) => r.url)
    expect(gets.filter((u) => u === `${base()}?heldBy=user:${ids.bob}`).length).toBe(1)
    expect(gets.some((u) => u.startsWith(`${base()}/`))).toBe(false)
  })

  it("shows a group's roles in its dialog", async () => {
    await open('groups', (d) => {
      const g = d.admin.groups.find((x) => x.id === ids.team)!
      addRole(d, ids.tenant, { name: 'Team lead', keys: ['tenant.groups.manage'], groups: [g.id] })
    })
    await settle(() => document.querySelector(`tr[data-group="${ids.team}"]`) !== null, 'the groups')
    await click(document.querySelector(`tr[data-group="${ids.team}"] button`))
    await settle(() => top().querySelector('[data-slot="subject-roles"]') !== null, 'the roles of the group')
    await settle(() => top().querySelector('[data-slot="subject-roles"] [data-role]') !== null, 'the role')
    expect(top().querySelector('[data-slot="subject-roles"]')!.textContent).toContain('Team lead')
    // Add the other one.
    await type(top().querySelector<HTMLSelectElement>('[data-slot="subject-roles"] select')!, ids.auditors)
    await click(button(tr.subject.confirm, top()))
    await settle(() => sent().includes(`PUT ${base()}/${ids.auditors}/holders/group/${ids.team}`), 'given')
  })
})

describe("a person's page in the person's own organisation", () => {
  it('has a Roles tab with their roles, while roles are on', async () => {
    m = await mount(
      <SidebarProvider>
        <Routes>
          <Route path="/admin/*" element={<AdminGate />} />
        </Routes>
      </SidebarProvider>,
      {
        signIn: true,
        fixtures: {
          mode: 'accounts',
          empty: true,
          data: (d) => {
            tenancyOn(d)
            ids.tenant = addTenant(d, 'acme', 'Acme').id
            const bob = addPerson(d, 'bob')
            ids.bob = bob.id
            // The administrator's own organisation is Acme: its administrator, with none of the site's keys.
            asTenantAdmin(d)
            d.auth.users[0].tenant = { id: ids.tenant, slug: 'acme', name: 'Acme' }
            d.features['features.customRoles'] = true
            ids.auditors = addRole(d, ids.tenant, {
              name: 'Auditors',
              keys: ['tenant.audit.read'],
              people: [bob.id],
            }).id
          },
        },
        entries: () => [`/admin/user/${ids.bob}/roles`],
      },
    )
    await settle(() => document.querySelector('[data-slot="subject-roles"] [data-role]') !== null, "bob's roles")
    expect(document.querySelector('[data-slot="subject-roles"]')!.textContent).toContain('Auditors')
    expect(m!.requests.some((r) => r.url === `/api/admin/tenants/${ids.tenant}/roles`)).toBe(true)
  })
})

describe('the step-up of the writes', () => {
  it('asks to verify again before a role is made, and goes on with it after', async () => {
    await open('roles', (d) => void (d.auth.reverify = reverifyData({ methods: ['password'] })))
    await settle(() => button(tr.createOrg) !== null, 'the page')
    await click(button(tr.createOrg))
    await settle(() => dialogs().length > 0, 'the editor')
    await type(top().querySelector<HTMLInputElement>('input')!, 'Stepped')
    await click(top().querySelector('button[type="submit"]'))
    await settle(() => document.querySelector('[data-testid="reverify-dialog"]') !== null, 'the step-up')
    expect(sent().filter((s) => s.startsWith('POST /api/admin/tenants')).length).toBe(1)
    const dlg = document.querySelector<HTMLElement>('[data-testid="reverify-dialog"]')!
    await type(dlg.querySelector<HTMLInputElement>('input[type="password"]')!, 'admin123')
    await click([...dlg.querySelectorAll('button')].find((b) => b.textContent?.includes(trv.passwordSubmit)))
    await settle(
      () => text().includes('Stepped') && document.querySelector('[data-testid="reverify-dialog"]') === null,
      'made',
    )
    expect(sent().filter((s) => s === `POST ${base()}`).length).toBe(2)
  })
})
