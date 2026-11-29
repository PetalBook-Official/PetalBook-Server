// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { Route, Routes } from 'react-router'
import { SidebarProvider } from '@/components/ui/sidebar'
import { tc } from '@/i18n/console'
import { click, installDomShims, mount, settle, type FxMounted } from '@/testing/harness'
import { addPerson, addTenant, tenancyOn } from '@/testing/adminScene'
import { AdminGate } from '../AdminGate'

// An organization's members page: the role and the state of a membership, its removal, and no control of the account.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
})

let tenant = ''
let person = ''
async function open() {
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
          tenant = addTenant(d, 'acme', 'Acme').id
          person = addPerson(d, 'bob').id
          d.admin.members[tenant] = [
            {
              userId: person,
              role: 'member',
              via: 'invite',
              state: 'active',
              emergency: false,
              joined: '2026-01-01T00:00:00Z',
            },
          ]
        },
      },
      entries: () => [`/admin/t/${tenant}/users`],
    },
  )
}
const row = () => document.querySelector(`[data-member="${person}"]`)
const items = () => [...document.querySelectorAll('[role="menuitem"]')]

describe('the members of an organization', () => {
  it('lists the membership and suspends it, offering no account action', async () => {
    await open()
    await settle(() => row() !== null, 'the member')
    await click(row()!.querySelector(`button[aria-label*="${tc.members.more}"]`))
    await settle(() => items().length > 0, 'the menu')
    const texts = items().map((i) => i.textContent)
    expect(texts).toContain(tc.members.suspend)
    expect(texts).toContain(tc.members.remove)
    expect(texts).not.toContain(tc.users.disable)
    await click(items().find((i) => i.textContent === tc.members.suspend))
    await settle(
      () => m!.requests.some((r) => r.method === 'PATCH' && r.url === `/api/admin/tenants/${tenant}/members/${person}`),
      'the state written',
    )
    await settle(() => row()?.textContent?.includes(tc.members.stateSuspended) === true, 'shown suspended')
  })
})
