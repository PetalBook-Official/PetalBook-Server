// @vitest-environment jsdom
import { useState } from 'react'
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, ApiError } from '@/api/client'
import { reverifyData, type ReverifyRec } from '@/api/fixtures/routes/reverify'
import { t } from '@/i18n'
import { tr } from '@/i18n/reverify'
import { click, installDomShims, mount, press, settle, type, type FxMounted } from '@/testing/harness'
import { reverifyLeave } from './ReverifyDialog'

// The step that asks a person to verify again before a high-risk action: one dialog for every such action, the
// request made again by itself, and what was typed kept.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

// A page with one high-risk action: making an address primary (the fixtures ask a stale session to verify first).
function Probe() {
  const [outcome, setOutcome] = useState('')
  const [draft, setDraft] = useState('typed so far')
  return (
    <div>
      <input aria-label="draft" value={draft} onChange={(e) => setDraft(e.target.value)} />
      <button
        type="button"
        onClick={() =>
          api.makePrimaryEmail('a@example.test').then(
            () => setOutcome('done'),
            (e: unknown) => setOutcome(e instanceof ApiError ? e.code : 'error'),
          )
        }
      >
        act
      </button>
      <p data-testid="outcome">{outcome}</p>
    </div>
  )
}

const dialog = () => document.querySelector<HTMLElement>('[data-testid="reverify-dialog"]')
const outcome = () => document.querySelector('[data-testid="outcome"]')?.textContent
const button = (label: string) =>
  [...(dialog()?.querySelectorAll<HTMLButtonElement>('button') ?? [])].find((b) => b.textContent?.includes(label))
const input = (selector: string) => dialog()!.querySelector<HTMLInputElement>(selector)!
const calls = (method: string, url: string) => m!.requests.filter((r) => r.method === method && r.url.startsWith(url))

async function open(over: Partial<ReverifyRec> = {}) {
  m = await mount(<Probe />, {
    signIn: true,
    fixtures: { mode: 'accounts', data: (d) => void (d.auth.reverify = reverifyData(over)) },
  })
  await click(document.querySelector('button'))
  await settle(() => dialog() !== null, 'the dialog')
}

describe('verifying again before a high-risk action', () => {
  it('offers the methods the person has, the passkey first, and a name and a role for the dialog', async () => {
    await open()
    const d = dialog()!
    expect(d.getAttribute('role')).toBe('dialog')
    expect(d.textContent).toContain(tr.title)
    const order = [...d.querySelectorAll('button, input')].map(
      (el) => (el as HTMLElement).textContent || (el as HTMLInputElement).type,
    )
    expect(order.findIndex((s) => s.includes(tr.passkey))).toBeLessThan(order.indexOf('password'))
    expect(order.indexOf('password')).toBeLessThan(order.findIndex((s) => s.includes(tr.emailMe)))
    // Touch targets are 44px on a phone.
    for (const b of [button(tr.passkey), button(tr.emailMe), button(tr.passwordSubmit)])
      expect(b!.className).toContain('h-11')
    expect(input('input[type="password"]').autocomplete).toBe('current-password')
  })

  it('offers only what the person has', async () => {
    await open({ methods: ['password'] })
    expect(button(tr.passkey)).toBeUndefined()
    expect(button(tr.emailMe)).toBeUndefined()
    expect(input('input[type="password"]')).not.toBeNull()
  })

  it('a password goes on with the action itself, keeping what was typed', async () => {
    await open()
    const draft = document.querySelector<HTMLInputElement>('input[aria-label="draft"]')!
    await type(input('input[type="password"]'), 'right')
    await click(button(tr.passwordSubmit))
    await settle(() => outcome() === 'done', 'the action')
    expect(dialog()).toBeNull()
    expect(draft.value).toBe('typed so far')
    // The refused request was made again, once.
    expect(calls('PUT', '/api/account/emails/primary')).toHaveLength(0)
    expect(calls('POST', '/api/account/emails/primary')).toHaveLength(2)
  })

  it('a wrong password is said so, and the field is emptied for another try', async () => {
    await open()
    await type(input('input[type="password"]'), 'wrong')
    await click(button(tr.passwordSubmit))
    await settle(() => dialog()!.textContent!.includes(tr.wrongPassword), 'the message')
    expect(dialog()!.querySelector('[role="alert"]')?.textContent).toBe(tr.wrongPassword)
    expect(input('input[type="password"]').value).toBe('')
    expect(outcome()).toBe('')
  })

  it('too many tries is a cool-down, not a wrong answer', async () => {
    await open()
    await type(input('input[type="password"]'), 'slow')
    await click(button(tr.passwordSubmit))
    await settle(() => dialog()!.textContent!.includes(tr.wait(t.auth.wait(20))), 'the cool-down')
    await type(input('input[type="password"]'), 'again')
    expect(button(tr.passwordSubmit)!.disabled).toBe(true)
    expect(button(tr.emailMe)!.disabled).toBe(true)
  })

  it('a mailed code: asked for, pasted with its spaces, checked', async () => {
    await open()
    await click(button(tr.emailMe))
    await settle(() => input('input[name="code"]') !== null, 'the code field')
    expect(dialog()!.textContent).toContain(tr.emailSent('admin@example.test'))
    const code = input('input[name="code"]')
    // What helps a phone and a password manager fill it.
    expect(code.autocomplete).toBe('one-time-code')
    expect(code.inputMode).toBe('numeric')
    expect(code.maxLength).toBe(6)
    // A wrong one first; the field is emptied.
    await type(code, '000 000')
    expect(code.value).toBe('000000')
    await click(button(tr.codeSubmit))
    await settle(() => dialog()!.textContent!.includes(tr.wrongCode), 'the message')
    expect(code.value).toBe('')
    // A new code may not be asked for at once; the right one is pasted with a space in it.
    expect(
      button(tr.resend) ??
        [...dialog()!.querySelectorAll('button')].find((b) => b.disabled && b.textContent?.includes(t.auth.wait(30))),
    ).toBeDefined()
    await type(code, '123 456')
    await click(button(tr.codeSubmit))
    await settle(() => outcome() === 'done', 'the action')
    expect(calls('POST', '/api/session/reverify/email/begin')).toHaveLength(1)
    expect(m!.fx.data.sent.mail.map((x) => x.kind)).toContain('reverify_code')
  })

  it('the code form can be left for another way', async () => {
    await open()
    await click(button(tr.emailMe))
    await settle(() => input('input[name="code"]') !== null, 'the code field')
    await click(button(tr.otherWays))
    await settle(() => button(tr.emailMe) !== undefined, 'the ways')
  })

  it('a passkey: the browser is asked with the server options', async () => {
    const get = vi.fn(async () => ({ toJSON: () => ({ id: 'cred', type: 'public-key', response: {} }) }))
    vi.stubGlobal('PublicKeyCredential', function PublicKeyCredential() {})
    vi.stubGlobal('navigator', { ...navigator, credentials: { get }, languages: ['zh-CN'], language: 'zh-CN' })
    await open()
    await click(button(tr.passkey))
    await settle(() => outcome() === 'done', 'the action')
    expect(get).toHaveBeenCalledTimes(1)
    expect(calls('POST', '/api/session/reverify/passkey/finish?ceremony=reverify')).toHaveLength(1)
  })

  it('a passkey prompt the person closes says so and offers the other ways', async () => {
    const get = vi.fn(async () => {
      throw new DOMException('closed', 'NotAllowedError')
    })
    vi.stubGlobal('PublicKeyCredential', function PublicKeyCredential() {})
    vi.stubGlobal('navigator', { ...navigator, credentials: { get }, languages: ['zh-CN'], language: 'zh-CN' })
    await open()
    await click(button(tr.passkey))
    await settle(() => dialog()!.textContent!.includes(tr.passkeyCancelled), 'the message')
    expect(button(tr.passwordSubmit)).toBeDefined()
    expect(outcome()).toBe('')
  })

  it('a browser without passkeys says so', async () => {
    vi.stubGlobal('PublicKeyCredential', undefined)
    await open()
    await click(button(tr.passkey))
    await settle(() => dialog()!.textContent!.includes(tr.passkeyUnsupported), 'the message')
  })

  it('giving up (Cancel or Escape) leaves the action refused, and nothing is done', async () => {
    await open()
    await click(button(tr.cancel))
    await settle(() => outcome() === 'reverify_required', 'the refusal')
    expect(dialog()).toBeNull()
    await click(document.querySelector('button'))
    await settle(() => dialog() !== null, 'the dialog again')
    await press(dialog()!, 'Escape')
    await settle(() => dialog() === null, 'closed by Escape')
  })

  it('a person who only signs in through a provider is told how, and goes back to this page', async () => {
    const to = vi.spyOn(reverifyLeave, 'to').mockImplementation(() => undefined)
    await open({
      methods: ['signin'],
      signin: [{ slug: 'company', name: 'Company SSO', start: '/api/auth/oidc/company/start' }],
    })
    expect(dialog()!.textContent).toContain(tr.signInOnly)
    await click(button(tr.signInWith('Company SSO')))
    expect(to).toHaveBeenCalledWith(
      `/api/auth/oidc/company/start?return=${encodeURIComponent(window.location.pathname)}`,
    )
  })

  it('with no provider to name, signing in again is from the sign-in page', async () => {
    const to = vi.spyOn(reverifyLeave, 'to').mockImplementation(() => undefined)
    await open({ methods: ['signin'], signin: [] })
    await click(button(tr.signInAgain))
    await settle(() => to.mock.calls.length === 1, 'the navigation')
    expect(String(to.mock.calls[0][0])).toMatch(/^\/login\?return=/)
    expect(calls('POST', '/api/logout')).toHaveLength(1)
  })

  it('two actions refused together share one dialog and both go on', async () => {
    await open()
    const second = api.makePrimaryEmail('b@example.test')
    await type(input('input[type="password"]'), 'right')
    await click(button(tr.passwordSubmit))
    await second
    await settle(() => outcome() === 'done', 'the action')
    expect(document.querySelectorAll('[data-testid="reverify-dialog"]')).toHaveLength(0)
  })

  it('a fresh session is not asked, and ensureFresh says so from the state', async () => {
    m = await mount(<Probe />, {
      signIn: true,
      fixtures: { mode: 'accounts', data: (d) => void (d.auth.reverify = reverifyData({ stale: false })) },
    })
    const { ensureFresh } = await import('@/api/client')
    expect(await ensureFresh()).toBe(true)
    expect(dialog()).toBeNull()
    await click(document.querySelector('button'))
    await settle(() => outcome() === 'done', 'the action')
    expect(dialog()).toBeNull()
  })

  it('ensureFresh asks first when the state says the session is stale', async () => {
    m = await mount(<Probe />, {
      signIn: true,
      fixtures: { mode: 'accounts', data: (d) => void (d.auth.reverify = reverifyData({ methods: ['password'] })) },
    })
    const { ensureFresh } = await import('@/api/client')
    const asked = ensureFresh()
    await settle(() => dialog() !== null, 'the dialog')
    await type(input('input[type="password"]'), 'right')
    await click(button(tr.passwordSubmit))
    expect(await asked).toBe(true)
  })
})
