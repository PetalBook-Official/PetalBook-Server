// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { Route, Routes } from 'react-router'
import { click, installDomShims, mount, settle, type FxMounted } from '@/testing/harness'
import { torg } from '@/i18n/orgs'
import InvitePage from './InvitePage'

// An invitation to an organization, opened by a person who is signed in: they accept it as themself (it makes a
// membership of their account), or go on to make another account.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
  window.location.hash = ''
})

const routes = (
  <Routes>
    <Route path="/invite" element={<InvitePage />} />
    <Route path="*" element={<div data-testid="elsewhere">elsewhere</div>} />
  </Routes>
)
const text = () => document.body.textContent ?? ''
const gamma = { id: '01TNGAMMA', slug: 'gamma', name: 'Gamma Labs' }

async function open(signIn: boolean, tenant: typeof gamma | undefined = gamma) {
  window.location.hash = '#inv-org'
  m = await mount(routes, {
    signIn,
    entries: ['/invite'],
    fixtures: { mode: 'accounts', invite: { token: 'inv-org', role: 'editor' as never, tenant } },
  })
}

describe('accepting an invitation as the account that is signed in', () => {
  it('offers to join the organization as the account, and does it without a new account', async () => {
    await open(true)
    await settle(() => document.querySelector('[data-slot="invite-accept-account"]') !== null, 'the offer')
    expect(text()).toContain(torg.accept.heading('Gamma Labs'))
    // The form that makes a new account waits behind "use another account".
    expect(document.querySelector('form input[autocomplete="username"]')).toBeNull()
    const go = [...document.querySelectorAll<HTMLElement>('button')].find(
      (b) => b.textContent === torg.accept.button('Gamma Labs'),
    )!
    await click(go)
    await settle(() => document.querySelector('[data-slot="invite-accepted"]') !== null, 'accepted')
    expect(text()).toContain(torg.accept.done('Gamma Labs'))
    expect(m!.requests.some((r) => r.url === '/api/account/invites/accept')).toBe(true)
    expect(m!.requests.some((r) => r.url === '/api/invites/accept')).toBe(false)
  })

  it('shows the form that makes an account for someone who is not signed in', async () => {
    await open(false)
    await settle(() => document.querySelector('form input[autocomplete="username"]') !== null, 'the form')
    expect(document.querySelector('[data-slot="invite-accept-account"]')).toBeNull()
  })

  it('goes on to the form when the person chooses another account', async () => {
    await open(true)
    await settle(() => document.querySelector('[data-slot="invite-accept-account"]') !== null, 'the offer')
    await click([...document.querySelectorAll<HTMLElement>('button')].find((b) => b.textContent === torg.accept.other)!)
    await settle(() => document.querySelector('form input[autocomplete="username"]') !== null, 'the form')
  })
})
