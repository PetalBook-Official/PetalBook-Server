import { afterEach, describe, expect, it } from 'vitest'
import { createFixtureServer, type FixtureServer } from './server'
import type { FixtureOptions } from './data/model'
import { isHighRisk, reverifyData } from './routes/reverify'

// The dev mock's switches (dev/mock.ts) and the routes the fixtures ask to verify again on (routes/reverify.ts).

// The mock is a Node file of the dev server (it has Node's types, which the app's program has not): it is loaded by a path
// the type checker does not follow.
const DEV_MOCK = '../../../dev/mock.ts'
const { optionsFromEnv } = (await import(/* @vite-ignore */ DEV_MOCK)) as { optionsFromEnv: () => FixtureOptions }

// The app's program has no Node types: the environment of the test process, as the mock reads it.
declare const process: { env: Record<string, string | undefined> }
const env = process.env

const KEYS = ['MOCK_MODE', 'MOCK_ORGS', 'MOCK_EMERGENCY', 'MOCK_SCOPED', 'MOCK_HOME']
afterEach(() => {
  for (const k of KEYS) delete env[k]
})
const mock = (set: Record<string, string>) => {
  Object.assign(env, { MOCK_MODE: 'accounts', ...set })
  return createFixtureServer(optionsFromEnv())
}
const get = (fx: FixtureServer, path: string, headers?: Record<string, string>) =>
  fx.handle('GET', path, undefined, new Headers(headers))

describe('MOCK_SCOPED', () => {
  it('opens a session that is for Acme alone, with the account answering as such', () => {
    const fx = mock({ MOCK_ORGS: '1', MOCK_SCOPED: '1' })
    const user = (
      get(fx, '/api/session').body as { user: { scoped?: string; current?: string; tenants: { slug: string }[] } }
    ).user
    expect(user.scoped).toBeTruthy()
    expect(user.current).toBe(user.scoped)
    expect(user.tenants.map((t) => t.slug)).toEqual(['acme'])
    // What it may do is Acme's: not the whole site's.
    expect((user as { siteAdmin?: boolean }).siteAdmin).toBe(false)
  })

  it('is not scoped without the switch, and needs the organisations', () => {
    const fx = mock({ MOCK_ORGS: '1' })
    expect((get(fx, '/api/session').body as { user?: { scoped?: string } }).user?.scoped).toBeUndefined()
    delete env.MOCK_ORGS
    expect(() => mock({ MOCK_SCOPED: '1' })).toThrow(/MOCK_ORGS/)
  })
})

describe('MOCK_EMERGENCY', () => {
  it('has the emergency administrator ready, and the second administrator of Acme not ready', () => {
    const fx = mock({ MOCK_ORGS: '1', MOCK_EMERGENCY: '1' })
    fx.handle('POST', '/api/login', JSON.stringify({ username: 'admin', password: 'petalbook-admin' }))
    const acme = (fx.handle('GET', '/api/admin/tenants').body as { items: { id: string; slug: string }[] }).items.find(
      (t) => t.slug === 'acme',
    )!
    const members = (
      get(fx, `/api/admin/tenants/${acme.id}/members`).body as {
        members: { emergency: boolean; ready: boolean; role: string }[]
      }
    ).members
    const emergency = members.filter((m) => m.emergency)
    expect(emergency).toHaveLength(1)
    expect(emergency[0].ready).toBe(true)
    const other = members.filter((m) => !m.emergency && m.role === 'admin')
    expect(other).toHaveLength(1)
    expect(other[0].ready).toBe(false)
  })
})

describe('the routes that ask to verify again', () => {
  const asks = (method: string, path: string, body: unknown = {}, d = undefined) => isHighRisk(method, path, body, d)

  it('are the routes the server pins as always asking', () => {
    for (const [m, p] of [
      ['POST', '/api/account/tokens'],
      ['PUT', '/api/admin/mail'],
      ['PUT', '/api/admin/security'],
      ['POST', '/api/admin/providers'],
      ['PUT', '/api/admin/providers/x'],
      ['PATCH', '/api/admin/providers/x'],
      ['DELETE', '/api/admin/providers/x'],
      ['POST', '/api/admin/providers/github/manifest'],
      ['POST', '/api/admin/providers/github/manifest/retry'],
      ['POST', '/api/admin/tenants/T1/providers'],
      ['PATCH', '/api/admin/tenants/T1/providers/x'],
      ['DELETE', '/api/admin/tenants/T1/domains/example.com'],
      ['PUT', '/api/admin/tenants/T1/members/U1/emergency'],
    ])
      expect(asks(m, p), `${m} ${p}`).toBe(true)
    expect(asks('GET', '/api/admin/mail')).toBe(false)
  })

  it('ask only for the requests the handler says: a rule of signing in, an administrator made, a way in changed', () => {
    expect(asks('PUT', '/api/admin/settings/signin.mode')).toBe(true)
    expect(asks('PUT', '/api/admin/settings/registration.mode')).toBe(true)
    expect(asks('PUT', '/api/admin/settings/features.tenancy')).toBe(false)
    expect(asks('PUT', '/api/admin/tenants/T1/settings/signin.captcha')).toBe(true)
    expect(asks('PUT', '/api/admin/tenants/T1/settings/mail.from')).toBe(false)

    expect(asks('POST', '/api/invites', { role: 'admin' })).toBe(true)
    expect(asks('POST', '/api/invites', { role: 'member', siteAdmin: true })).toBe(true)
    expect(asks('POST', '/api/invites', { role: 'member' })).toBe(false)
    expect(asks('POST', '/api/admin/users', { username: 'x' })).toBe(true)
    expect(asks('POST', '/api/admin/members/batch', { rows: [{ user: 'a', role: 'admin' }] })).toBe(true)
    expect(asks('POST', '/api/admin/members/batch', { dryRun: true, rows: [{ user: 'a', role: 'admin' }] })).toBe(false)
    expect(asks('POST', '/api/admin/members/batch', { rows: [{ user: 'a', role: 'member' }] })).toBe(false)
    expect(asks('PATCH', '/api/admin/tenants/T1/members/U1', { role: 'admin' })).toBe(true)
    expect(asks('PATCH', '/api/admin/tenants/T1/members/U1', { role: 'member' })).toBe(false)

    expect(asks('PATCH', '/api/users/U1', { role: 'admin' })).toBe(true)
    expect(asks('PATCH', '/api/users/U1', { disabled: true })).toBe(true)
    expect(asks('PATCH', '/api/users/U1', { name: 'New name' })).toBe(false)
    expect(asks('PATCH', '/api/users/U1', { quota: {} })).toBe(false)
    for (const [m, p] of [
      ['POST', '/api/users/U1/password'],
      ['POST', '/api/users/U1/password-reset'],
      ['DELETE', '/api/users/U1/passkeys/K1'],
      ['DELETE', '/api/users/U1'],
      ['DELETE', '/api/users/U1/sessions'],
      ['DELETE', '/api/users/U1/sessions/S1'],
      ['DELETE', '/api/users/U1/links/L1'],
    ])
      expect(asks(m, p), `${m} ${p}`).toBe(true)
  })

  it('ask for a confirmed bulk action exactly when its single twin asks', () => {
    const fx = createFixtureServer({ mode: 'accounts' })
    const d = (fx as unknown as { data: { admin: { confirms: Record<string, { action: string }> } } }).data
    const plans = { a: 'delete_users', b: 'set_emergency', c: 'delete_spaces', d: 'purge' }
    for (const [token, action] of Object.entries(plans)) d.admin.confirms[token] = { action }
    const bulk = (confirm: string) => isHighRisk('POST', '/api/admin/bulk', { confirm }, d as never)
    expect([bulk('a'), bulk('b'), bulk('c'), bulk('d')]).toEqual([true, true, false, false])
    expect(reverifyData().stale).toBe(true)
  })
})

describe('MOCK_HOME', () => {
  const dashboard = (fx: FixtureServer) => {
    fx.handle('POST', '/api/login', JSON.stringify({ username: 'admin', password: 'petalbook-admin' }))
    return get(fx, '/api/admin/dashboard').body as {
      attention: { items: { kind: string }[] }
      capacity: { people: { count: number } }
      sensitive: { items: unknown[] }
    }
  }

  it('has something wrong in every place of the home, and a clean scene without it', () => {
    const wrong = dashboard(mock({ MOCK_ORGS: '1' }))
    expect(wrong.attention.items.length).toBeGreaterThan(5)
    expect(wrong.capacity.people.count).toBeGreaterThan(0)
    expect(wrong.sensitive.items.length).toBeGreaterThan(0)
    const clean = dashboard(mock({ MOCK_ORGS: '1', MOCK_HOME: 'clean' }))
    expect(clean.attention.items).toEqual([])
    expect(clean.capacity.people.count).toBe(0)
    expect(clean.sensitive.items).toEqual([])
  })
})
