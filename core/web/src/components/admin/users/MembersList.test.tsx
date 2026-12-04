// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { Route, Routes } from 'react-router'
import { SidebarProvider } from '@/components/ui/sidebar'
import { tc } from '@/i18n/console'
import { click, installDomShims, mount, settle, type FxMounted } from '@/testing/harness'
import { addPerson, addTenant, tenancyOn } from '@/testing/adminScene'
import type { FixtureData } from '@/api/fixtures/data/model'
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
let other = ''
let readyId = ''
async function open(more?: (d: FixtureData) => void) {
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
          // An administrator with a passkey (ready), and one without (not ready).
          const ready = addPerson(d, 'rita', { passkeys: 1 })
          const bare = addPerson(d, 'sam', { passkeys: 0 })
          other = bare.id
          const at = (userId: string, role: 'admin' | 'member') => ({
            userId,
            role,
            via: 'invite',
            state: 'active' as const,
            emergency: false,
            joined: '2026-01-01T00:00:00Z',
          })
          d.admin.members[tenant] = [at(person, 'member'), at(ready.id, 'admin'), at(bare.id, 'admin')]
          readyId = ready.id
          more?.(d)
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

  it('designates an emergency account with the confirmation, and shows who is ready', async () => {
    await open()
    await settle(() => row() !== null, 'the member')
    // None yet: the page says so, and what it is for.
    expect(document.querySelector('[data-slot="emergency-accounts"]')?.textContent).toContain(tc.members.emergencyNone)
    // A person with no passkey cannot be made one: the menu says why and does not offer it.
    const menuOf = async (id: string) => {
      await click(
        document.querySelector(`[data-member="${id}"]`)!.querySelector(`button[aria-label*="${tc.members.more}"]`),
      )
      await settle(() => items().length > 0, 'the menu')
    }
    await menuOf(other)
    const unready = items().find((i) => i.textContent?.includes(tc.members.makeEmergency))!
    expect(unready.getAttribute('aria-disabled')).toBe('true')
    expect(unready.textContent).toContain(tc.members.notReadyHint)
    document.body.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
    await settle(() => items().length === 0, 'the menu closing')
    // A person with both: the plan is asked first (the confirmation), then the change is made with its token.
    await menuOf(readyId)
    await click(items().find((i) => i.textContent?.includes(tc.members.makeEmergency)))
    await settle(
      () =>
        document
          .querySelector('[data-slot="emergency-dialog"]')
          ?.textContent?.includes(tc.members.emergencyDialog.count(0)) === true,
      'the plan',
    )
    expect(m!.requests.some((r) => r.method === 'POST' && r.url === '/api/admin/confirm')).toBe(true)
    await click(
      [...document.querySelectorAll('button')].find((b) => b.textContent === tc.members.emergencyDialog.confirmMake),
    )
    await settle(
      () =>
        m!.requests.some(
          (r) => r.method === 'PUT' && r.url === `/api/admin/tenants/${tenant}/members/${readyId}/emergency`,
        ),
      'the change written',
    )
    const put = m!.requests.find((r) => r.method === 'PUT' && r.url.endsWith('/emergency'))!
    expect(JSON.parse(put.body ?? '{}')).toMatchObject({ emergency: true })
    expect(JSON.parse(put.body ?? '{}').confirm).toMatch(/^c_/)
    await settle(
      () =>
        document
          .querySelector('[data-slot="emergency-accounts"]')
          ?.textContent?.includes(tc.members.emergencyCount(1)) === true,
      'counted',
    )
    expect(document.querySelector('[data-slot="emergency-accounts"]')?.textContent).not.toContain(
      tc.members.emergencyNone,
    )
  })

  it('warns, on the whole console, while single sign-on is required and no emergency account is ready', async () => {
    await open((d) => {
      d.admin.tenantRules[tenant] = { 'signin.ssoOnly': { value: true, lower: null, inEffect: true } }
    })
    await settle(() => row() !== null, 'the member')
    await settle(() => document.querySelector('[data-slot="emergency-warning"]') !== null, 'the warning')
    const warning = document.querySelector('[data-slot="emergency-warning"]')!
    expect(warning.getAttribute('role')).toBe('alert')
    expect(warning.textContent).toContain(tc.emergencyWarning.title)
    // The members page says it where the emergency accounts are.
    expect(document.querySelector('[data-slot="emergency-accounts"] [role="alert"]')?.textContent).toContain(
      tc.members.emergencyRequired,
    )
  })

  it('does not warn while single sign-on is not required', async () => {
    await open()
    await settle(() => row() !== null, 'the member')
    expect(document.querySelector('[data-slot="emergency-warning"]')).toBeNull()
  })
})
