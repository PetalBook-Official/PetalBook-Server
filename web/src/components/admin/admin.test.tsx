// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { act } from 'react'
import { Route, Routes } from 'react-router'
import { api, markSignedIn } from '@/api/client'
import { applySession } from '@/api/hooks'
import { SidebarProvider } from '@/components/ui/sidebar'
import { t } from '@/i18n'
import { tp } from '@/i18n/people'
import { tc } from '@/i18n/console'
import { ta } from '@/i18n/admin'
import { tg } from '@/i18n/manage'
import { byLabel, click, installDomShims, locationText, mount, settle, type, type FxMounted } from '@/testing/harness'
import type { FixtureData } from '@/api/fixtures/data/model'
import { addPerson, addSpace } from '@/testing/adminScene'
import { AdminGate } from './AdminGate'

// The administration pages, against the fixture server.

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
const text = () => document.body.textContent ?? ''
const heading = () => document.querySelector('h1')?.textContent
const navLinks = () => [...document.querySelectorAll(`nav[aria-label="${tc.nav}"] a`)].map((a) => a.textContent)
const rows = () => [...document.querySelectorAll<HTMLElement>('tbody tr[data-space]')]
const rowOf = (name: string) => rows().find((r) => r.querySelector('th')?.textContent?.includes(name))!
const menuItem = (label: string) =>
  [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].findLast((e) => e.textContent?.trim() === label)!
const adminCalls = () => m!.requests.filter((r) => r.url.startsWith('/api/admin') || r.url.startsWith('/api/users'))

async function openMenu(name: string) {
  // On a slow runner the menu of the previous action can still be mounted, and
  // a click can be lost: click the trigger until it says it is open, then wait
  // for its items.
  const trigger = byLabel(ta.spaces.moreFor(name)) as HTMLElement
  const open = () =>
    trigger.getAttribute('aria-expanded') === 'true' && document.querySelectorAll('[role="menuitem"]').length > 0
  const until = Date.now() + 5_000
  while (Date.now() < until) {
    if (open()) return
    if (trigger.getAttribute('aria-expanded') !== 'true') await click(trigger)
    const retry = Date.now() + 1_000
    while (!open() && Date.now() < retry) {
      await act(async () => {
        await new Promise((r) => setTimeout(r, 20))
      })
    }
  }
  if (!open()) throw new Error('never happened: the actions')
}

describe('who can reach the administration', () => {
  it('an administrator of an accounts server has it: the home first, then the sections in their groups', async () => {
    m = await mount(routes, { entries: ['/admin'], signIn: true, fixtures: { mode: 'accounts' } })
    await settle(() => document.querySelector('[data-slot="home"]') !== null, 'the home')
    expect(locationText()).toBe('/admin')
    expect(heading()).toBe(tc.sections.home)
    expect(navLinks()).toEqual([
      tc.sections.home,
      tc.sections.users,
      tc.sections.groups,
      tc.sections.tenants,
      tc.sections.spaces,
      tc.sections.storage,
      tc.sections.settings,
      tc.sections.security,
      tc.sections.mail,
      tc.sections.daily,
      tc.sections.audit,
      tc.sections.status,
    ])
    expect(document.querySelector('nav [aria-current="page"]')?.textContent).toBe(tc.sections.home)
    // The users are one click away, with their invitations.
    await click([...document.querySelectorAll('nav a')].find((a) => a.textContent === tc.sections.users))
    await settle(() => locationText() === '/admin/users' && text().includes(tc.users.invite), 'users and invites')
  })

  it('a member gets the page every unknown address gets, and nothing of the administration is asked for', async () => {
    // Nobody is signed in when the page opens; then a member signs in.
    m = await mount(routes, {
      entries: ['/admin/spaces'],
      fixtures: { mode: 'accounts', data: (d) => void addPerson(d, 'carol') },
    })
    await act(async () => {
      applySession(m!.qc, (await api.login({ identifier: 'carol', password: 'a-long-password' })).user)
    })
    await settle(() => text().includes(t.notFound), 'not found')
    expect(heading()).toBeUndefined()
    expect(text()).not.toContain(tc.sections.spaces)
    // Only the list of what they administer is asked (a member may administer another tenant), and it is empty.
    await settle(() => adminCalls().length > 0, 'the list asked')
    expect(adminCalls().map((r) => r.url)).toEqual(['/api/admin/scopes'])
  })

  it('a single-user server has no administration: the address is not found', async () => {
    m = await mount(routes, { entries: ['/admin/spaces'], fixtures: { mode: 'single' } })
    await settle(() => text().includes(t.notFound), 'not found')
    expect(heading()).toBeUndefined()
    expect(adminCalls()).toEqual([])
  })

  it('someone not signed in does not get it either', async () => {
    m = await mount(routes, { entries: ['/admin'], fixtures: { mode: 'accounts' } })
    await settle(() => text().includes(t.notFound), 'not found')
    expect(adminCalls()).toEqual([])
    markSignedIn()
  })
})

describe('all spaces', () => {
  const open = (setup?: (d: FixtureData) => void) =>
    mount(routes, {
      entries: ['/admin/spaces'],
      signIn: true,
      fixtures: { mode: 'accounts', data: (d) => void setup?.(d) },
    })

  it('is a table with the owner, the members, a dash for a size not measured, sync and the state; personal spaces are marked', async () => {
    m = await open((d) => {
      const tang = addPerson(d, 'tang')
      addSpace(d, 'tang 的空间', { owner: tang, personal: true })
      addSpace(d, '团队空间', { owner: tang, extra: { members: 2 } })
    })
    await settle(() => rows().length === 3, 'three spaces')
    const team = rowOf('团队空间')
    const cells = [...team.querySelectorAll('td')].map((c) => c.textContent)
    // The first cell is the tick box of a bulk action.
    expect(cells[1]).toContain('名 tang')
    expect(cells[2]).toBe('2')
    expect(cells[3]).toContain(ta.spaces.notMeasured)
    expect(cells[4]).toContain(tg.where.names.server)
    expect(cells[4]).toContain(tg.where.counted)
    expect(cells[5]).toBe(ta.spaces.syncStates.local)
    expect(cells[6]).toContain(ta.spaces.active)
    expect(team.textContent).not.toContain(ta.spaces.personal)
    expect(rows().filter((r) => r.textContent?.includes(ta.spaces.personal))).toHaveLength(2)
    // The way into a space's content.
    expect(team.querySelector('a')!.getAttribute('href')).toMatch(/^\/s\/[^/]+\/$/)
    expect(text()).toContain(tc.table.page(1))
    expect([...document.querySelectorAll('button')].find((b) => b.textContent === tc.table.next)!.disabled).toBe(true)
  })

  it('measures one space on request and shows the size in human units', async () => {
    m = await open()
    await settle(() => rows().length === 1, 'the personal space')
    const row = rows()[0]
    expect(row.textContent).toContain(ta.spaces.notMeasured)
    // Measuring finds 2 KB in it.
    m.fx.data.admin.spaceExtra[m.fx.data.spaces[0].info.id] = { sizeBytes: 2048, sizeAt: '2026-11-20T08:00:00Z' }
    await click(
      row.querySelector(
        `button[aria-label="${t.fmt.labelled(ta.spaces.measure, row.querySelector('th')!.textContent!.replace(ta.spaces.personal, ''))}"]`,
      ),
    )
    await settle(() => /\d+(\.\d)? (KB|MB)/.test(rowOf('').textContent ?? ''), 'a size')
    expect(m.requests.some((r) => r.method === 'POST' && /\/api\/admin\/spaces\/[^/]+\/size$/.test(r.url))).toBe(true)
    expect(rows()[0].textContent).not.toContain(ta.spaces.notMeasured)
  })

  it("shows 50 at a time, pages on with next and previous, and the page size is the reader's own", async () => {
    m = await open((d) => {
      for (let i = 1; i <= 55; i++) addSpace(d, `空间 ${String(i).padStart(2, '0')}`)
    })
    await settle(() => rows().length === 50, 'the first page')
    expect(text()).toContain(tc.table.page(1))
    const button = (label: string) =>
      [...document.querySelectorAll('button')].find((b) => b.textContent === label) as HTMLButtonElement
    expect(button(tc.table.previous).disabled).toBe(true)
    await click(button(tc.table.next))
    await settle(() => rows().length === 6 && text().includes(tc.table.page(2)), 'the rest')
    expect(button(tc.table.next).disabled).toBe(true)
    const listed = m.requests
      .filter((r) => r.url.startsWith('/api/admin/spaces?'))
      .map((r) => new URL(r.url, 'http://x').searchParams)
    expect(listed[0].get('limit')).toBe('50')
    expect(listed[0].get('cursor')).toBeNull()
    expect(listed.some((q) => q.get('cursor'))).toBe(true)
    await click(button(tc.table.previous))
    await settle(() => rows().length === 50, 'back on the first page')
    // The page size is a preference of this browser: another size asks the server for it, and is kept.
    await type(document.querySelector<HTMLSelectElement>('[data-slot="table-footer"] select')!, '25')
    await settle(() => rows().length === 25, 'a page of 25')
    expect(JSON.parse(localStorage.getItem('pb.table.admin-spaces')!).pageSize).toBe(25)
  })

  it('searches by name once typing stops, and says when nothing matches', async () => {
    m = await open((d) => {
      for (const name of ['苹果园', '苹果酱', '香蕉']) addSpace(d, name)
    })
    await settle(() => rows().length === 4, 'all spaces')
    const box = document.querySelector<HTMLInputElement>(`input[aria-label="${ta.spaces.search}"]`)!
    await type(box, '苹果')
    await settle(() => rows().length === 2, 'the matches')
    expect(m.requests.some((r) => new URL(r.url, 'http://x').searchParams.get('q') === '苹果')).toBe(true)
    await type(box, '没有这个')
    await settle(() => text().includes(ta.spaces.noMatch('没有这个')), 'no match')
  })

  it('transfers ownership to a chosen user', async () => {
    let space = ''
    let tang = ''
    m = await open((d) => {
      tang = addPerson(d, 'tang').id
      space = addSpace(d, '转让').info.id
    })
    await settle(() => rows().length === 2, 'spaces')
    await openMenu('转让')
    await click(menuItem(ta.spaces.transfer))
    await settle(() => document.querySelector('#transfer-to') !== null, 'the dialog')
    const pick = document.querySelector<HTMLSelectElement>('#transfer-to')!
    await settle(() => pick.options.length > 1, 'the users')
    // The current owner is not offered; the button waits for a choice.
    expect([...pick.options].map((o) => o.textContent)).toEqual([ta.spaces.transferChoose, '名 tang (tang)'])
    const confirm = () =>
      [...document.querySelectorAll('[role="dialog"] button')].find(
        (b) => b.textContent === ta.spaces.transferConfirm,
      ) as HTMLButtonElement
    expect(confirm().disabled).toBe(true)
    await type(pick, [...pick.options][1].value)
    await click(confirm())
    await settle(() => rowOf('转让').textContent!.includes('名 tang'), 'the new owner')
    const sent = m.requests.find((r) => r.method === 'POST' && r.url === `/api/admin/spaces/${space}/transfer`)!
    expect(JSON.parse(sent.body!)).toEqual({ userId: tang })
  })

  it('looks for the new owner by name on the server, never loading every user', async () => {
    m = await open((d) => {
      for (const name of ['tang', 'tangerine', 'mei']) addPerson(d, name)
      addSpace(d, '转让')
    })
    await settle(() => rows().length === 2, 'spaces')
    await openMenu('转让')
    await click(menuItem(ta.spaces.transfer))
    await settle(() => document.querySelector('#transfer-search') !== null, 'the dialog')
    const pick = document.querySelector<HTMLSelectElement>('#transfer-to')!
    await settle(() => pick.options.length > 1, 'the first users')
    await type(document.querySelector<HTMLInputElement>('#transfer-search')!, 'tang')
    await settle(
      () =>
        [...pick.options].map((o) => o.textContent).join() ===
        [ta.spaces.transferChoose, '名 tang (tang)', '名 tangerine (tangerine)'].join(),
      'the matches',
    )
    // Every request for users says what it wants and how many: none asks for the lot.
    const asked = m.requests
      .filter((r) => new URL(r.url, 'http://x').pathname === '/api/users')
      .map((r) => new URL(r.url, 'http://x').search)
    expect(asked.length).toBeGreaterThan(0)
    for (const q of asked) expect(q).toContain('limit=20')
    expect(asked.some((q) => q.includes('q=tang'))).toBe(true)
    // Disabled accounts are left out by the server, ahead of the limit.
    for (const q of asked) expect(q).toContain('enabled=1')
    // The pick stays when the search moves on.
    await type(pick, [...pick.options][1].value)
    await type(document.querySelector<HTMLInputElement>('#transfer-search')!, 'mei')
    await settle(() => [...pick.options].some((o) => o.textContent === '名 mei (mei)'), 'the other matches')
    expect(pick.selectedOptions[0].textContent).toBe('名 tang (tang)')
    await type(document.querySelector<HTMLInputElement>('#transfer-search')!, 'nobody-like-this')
    await settle(() => document.body.textContent!.includes(ta.spaces.transferNoMatch), 'no match')
  })

  it('disables a space after asking, and enables it again', async () => {
    m = await open((d) => void addSpace(d, '停用我'))
    await settle(() => rows().length === 2, 'spaces')
    await openMenu('停用我')
    await click(menuItem(ta.spaces.disable))
    await settle(() => document.querySelector('[role="alertdialog"]') !== null, 'the question')
    expect(document.querySelector('[role="alertdialog"]')!.textContent).toContain(ta.spaces.disableTitle('停用我'))
    await click(
      [...document.querySelectorAll('[role="alertdialog"] button')].find(
        (b) => b.textContent === ta.spaces.disableConfirm,
      ),
    )
    await settle(() => rowOf('停用我').textContent!.includes(ta.spaces.disabled), 'marked disabled')
    await openMenu('停用我')
    expect(document.body.textContent).not.toContain(ta.spaces.disable)
    await click(menuItem(ta.spaces.enable))
    await settle(() => !rowOf('停用我').textContent!.includes(ta.spaces.disabled), 'enabled again')
  })

  it('deletes a space once its name is typed: it goes to the recycle bin, with the days it stays', async () => {
    m = await open((d) => void addSpace(d, '删掉我'))
    await settle(() => rows().length === 2, 'spaces')
    await openMenu('删掉我')
    await click(menuItem(tg.spaces.delete))
    await settle(
      () => document.querySelector('#delete-confirm') !== null && text().includes(tg.del.daysLine(30)),
      'the dialog with the preview',
    )
    const confirm = () =>
      [...document.querySelectorAll('[role="dialog"] button')].find(
        (b) => b.textContent === tg.del.space.confirm,
      ) as HTMLButtonElement
    expect(confirm().disabled).toBe(true)
    await type(document.querySelector<HTMLInputElement>('#delete-confirm')!, '删掉')
    expect(confirm().disabled).toBe(true)
    await type(document.querySelector<HTMLInputElement>('#delete-confirm')!, '删掉我')
    expect(confirm().disabled).toBe(false)
    await click(confirm())
    await settle(() => text().includes(tg.del.space.deleted('删掉我')), 'the result')
    await click([...document.querySelectorAll('[role="dialog"] button')].find((b) => b.textContent === tg.bulk.close))
    await settle(() => rows().length === 1, 'the space is out of the table')
    expect(m.fx.data.admin.recycle.map((i) => i.space?.name)).toEqual(['删掉我'])
  })

  it('compares the typed name trimmed and normalised, and shows the name to copy', async () => {
    const name = 'Caf\u00e9'
    m = await open((d) => void addSpace(d, name))
    await settle(() => rows().length === 2, 'spaces')
    await openMenu(name)
    await click(menuItem(tg.spaces.delete))
    await settle(() => document.querySelector('#delete-confirm') !== null, 'the dialog')
    expect([...document.querySelectorAll('[role="dialog"] code')].map((c) => c.textContent)).toContain(name)
    const confirm = () =>
      [...document.querySelectorAll('[role="dialog"] button')].find(
        (b) => b.textContent === tg.del.space.confirm,
      ) as HTMLButtonElement
    // The same letters, composed the other way, with spaces around.
    await type(document.querySelector<HTMLInputElement>('#delete-confirm')!, ' Cafe\u0301  ')
    expect(confirm().disabled).toBe(false)
    await type(document.querySelector<HTMLInputElement>('#delete-confirm')!, 'cafe')
    expect(confirm().disabled).toBe(true)
  })

  it('a personal space cannot be transferred, and its deletion says it goes with its person', async () => {
    m = await open()
    await settle(() => rows().length === 1, 'the personal space')
    const name = rows()[0].querySelector('th span')!.textContent!
    await openMenu(name)
    expect(menuItem(ta.spaces.transfer).getAttribute('aria-disabled')).toBe('true')
    expect(menuItem(ta.spaces.disable).getAttribute('aria-disabled')).not.toBe('true')
    await click(menuItem(tg.spaces.delete))
    await settle(() => text().includes(tg.del.space.personalBlocked), 'the explanation')
    const confirm = [...document.querySelectorAll('[role="dialog"] button')].find(
      (b) => b.textContent === tg.del.space.confirm,
    ) as HTMLButtonElement
    await type(document.querySelector<HTMLInputElement>('#delete-confirm')!, name)
    expect(confirm.disabled).toBe(true)
  })
})

describe('server status and users', () => {
  it('shows what the server says about itself', async () => {
    m = await mount(routes, { entries: ['/admin/status'], signIn: true, fixtures: { mode: 'accounts' } })
    await settle(() => text().includes(ta.status.goVersion), 'the status')
    const rows = Object.fromEntries(
      [...document.querySelectorAll('dl > div')].map((r) => [
        r.querySelector('dt')!.firstChild!.textContent,
        r.querySelector('dd')!.textContent,
      ]),
    )
    expect(rows[ta.status.version]).toBe('fixture')
    expect(rows[ta.status.database]).toBe('sqlite')
    expect(rows[ta.status.spaces]).toBe('1')
    expect(rows[ta.status.users]).toBe('1')
    expect(rows[ta.status.disk]).toBe('50 GB')
    expect(rows[ta.status.uptime]).toBe(ta.status.duration(0, 0, 0))
  })

  it('users and invites are here: the list, the roles and the invite form', async () => {
    m = await mount(routes, { entries: ['/admin/users'], signIn: true, fixtures: { mode: 'accounts' } })
    await settle(() => text().includes(tc.users.invite), 'users')
    expect(text()).toContain('管理员')
    // The invites are a page of the section, with the form.
    expect(
      [...document.querySelectorAll('nav[aria-label="' + tc.tabsLabel + '"] a')].map((a) => a.textContent),
    ).toEqual([tc.tabs.users.all, tc.tabs.users.invites, tc.tabs.users.deleted])
    await click([...document.querySelectorAll('nav a')].find((a) => a.textContent === tc.tabs.users.invites))
    // Adding is behind a button: the dialog opens on the invitation link, with the file import beside it.
    await settle(() => text().includes(tp.add), 'the add button')
    await click([...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === tp.add))
    await settle(() => text().includes(t.users.createInvite), 'the invite form')
    expect(text()).toContain(tp.tabCsv)
  })
})
