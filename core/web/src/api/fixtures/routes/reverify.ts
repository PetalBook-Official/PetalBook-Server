// Verifying again before a high-risk action (docs/api.md, "Re-verification for high-risk actions"): while the data says
// the session is stale, the high-risk routes answer 403 `reverify_required` with the ways the person has, and any one
// of the ways makes it fresh. The fixture keeps no clock: a test or the dev mock says when the session is stale, and
// `again` makes it stale after each high-risk action, so that every one of them can be seen asking.

import type { ReverifyMethod, ReverifySignIn, ReverifyState } from '../../types.ts'
import type { AuthData, FixtureData } from '../data/model.ts'
import { Refusal, reply, type Route } from '../kit.ts'

export interface ReverifyRec {
  stale: boolean
  methods: ReverifyMethod[]
  addresses: string[]
  signin: ReverifySignIn[]
  // The session is stale again after each high-risk action.
  again: boolean
  // The code the mailed code is checked against, and how many wrong ones it has had.
  code: string
  tries: number
}

export const reverifyData = (over: Partial<ReverifyRec> = {}): ReverifyRec => ({
  stale: true,
  methods: ['passkey', 'password', 'email'],
  addresses: ['admin@example.test'],
  signin: [],
  again: false,
  code: '123456',
  tries: 0,
  ...over,
})

// The routes the real server asks for a fresh session, by method and path (internal/api/stepup.go: `highRiskRoutes`, which
// always ask, and `highRiskInHandler`, which ask for some requests: the condition is the body's, or the data's).
type Ask = (body: any, d: FixtureData) => boolean
const always: Ask = () => true
const T = '/api/admin/tenants/[^/]+'
// A rule of signing in or of who may join: a looser one is a way in, a tighter one can shut people out.
const rule = (key: string) => key.startsWith('signin.') || key.startsWith('registration.')
// What changes how a person signs in, or where their mail goes (a name, a quota or the storage exemption does not).
const SIGN_IN_FIELDS = ['username', 'role', 'disabled', 'passkeyRequired', 'email', 'emailVerified', 'siteAdmin']
// The actions of a confirmed bulk request whose single twin asks (`bulkTwins` and `bulkHighRisk`).
const BULK_ASKS = ['delete_users', 'disable_users', 'enable_users', 'change_capabilities', 'set_emergency']
const makesAdmin = (b: any) => b?.role === 'admin' || b?.siteAdmin === true

const HIGH_RISK: [string, RegExp, Ask][] = [
  // A person's own account.
  ['POST', /^\/api\/account\/password$/, always],
  ['POST', /^\/api\/account\/passkeys\/(begin|finish)$/, always],
  ['DELETE', /^\/api\/account\/passkeys\/[^/]+$/, always],
  ['POST', /^\/api\/account\/emails(\/primary)?$/, always],
  ['DELETE', /^\/api\/account\/emails\/[^/]+$/, always],
  ['POST', /^\/api\/account\/tokens$/, always],
  ['PATCH', /^\/api\/account$/, (b) => typeof b?.email === 'string'],
  ['POST', /^\/api\/account\/links\/[^/]+\/start$/, (b) => b?.purpose === 'signin' || b?.purpose === undefined],
  ['DELETE', /^\/api\/account\/links\/[^/]+$/, always],
  ['POST', /^\/api\/oauth\/consent$/, (b) => b?.approve === true],
  // An organisation's emergency accounts, its providers and its verified domains.
  ['PUT', new RegExp(`^${T}/members/[^/]+/emergency$`), always],
  ['DELETE', new RegExp(`^${T}/(providers|domains)/[^/]+$`), always],
  ['POST', new RegExp(`^${T}/providers$`), always],
  ['PATCH', new RegExp(`^${T}/providers/[^/]+$`), always],
  // Making, changing, deleting and giving an organisation's custom role.
  ['POST', new RegExp(`^${T}/roles$`), always],
  ['PATCH', new RegExp(`^${T}/roles/[^/]+$`), always],
  ['DELETE', new RegExp(`^${T}/roles/[^/]+$`), always],
  ['PUT', new RegExp(`^${T}/roles/[^/]+/holders/[^/]+/[^/]+$`), always],
  ['DELETE', new RegExp(`^${T}/roles/[^/]+/holders/[^/]+/[^/]+$`), always],
  // What makes a way in for someone else: the site's mail, its providers and its security rules.
  ['PUT', /^\/api\/admin\/(mail|security)$/, always],
  ['POST', /^\/api\/admin\/providers$/, always],
  ['PUT', /^\/api\/admin\/providers\/[^/]+$/, always],
  ['PATCH', /^\/api\/admin\/providers\/[^/]+$/, always],
  ['DELETE', /^\/api\/admin\/providers\/[^/]+$/, always],
  ['POST', /^\/api\/admin\/providers\/[^/]+\/manifest(\/retry)?$/, always],
  // An administrator acting on another person's account.
  ['POST', /^\/api\/users\/[^/]+\/(password|password-reset)$/, always],
  ['DELETE', /^\/api\/users\/[^/]+\/passkeys\/[^/]+$/, always],
  ['DELETE', /^\/api\/users\/[^/]+$/, always],
  ['PATCH', /^\/api\/users\/[^/]+$/, (b) => SIGN_IN_FIELDS.some((k) => b?.[k] !== undefined)],
  ['DELETE', /^\/api\/users\/[^/]+\/sessions(\/[^/]+)?$/, always],
  ['DELETE', /^\/api\/users\/[^/]+\/links\/[^/]+$/, always],
  // Making an account, or an administrator, makes a way in.
  ['POST', /^\/api\/admin\/users$/, always],
  ['POST', /^\/api\/invites$/, makesAdmin],
  [
    'POST',
    /^\/api\/admin\/members\/batch$/,
    (b) => !b?.dryRun && (b?.rows ?? []).some((r: any) => r?.role === 'admin'),
  ],
  ['PATCH', new RegExp(`^${T}/members/[^/]+$`), (b) => b?.role === 'admin' && b?.state !== 'suspended'],
  ['POST', /^\/api\/admin\/bulk$/, (b, d) => BULK_ASKS.includes(d.admin.confirms[b?.confirm]?.action)],
]
// A setting is high-risk by its key (a rule of signing in or of who may join), at the site and in an organisation.
const SETTING = new RegExp(`^(?:/api/admin|${T})/settings/([^/]+)$`)

export const isHighRisk = (method: string, path: string, body: unknown, d?: FixtureData): boolean => {
  if (method === 'PUT') {
    const key = SETTING.exec(path)?.[1]
    if (key !== undefined) return rule(decodeURIComponent(key))
  }
  return HIGH_RISK.some(([m, re, when]) => m === method && re.test(path) && when(body, d as FixtureData))
}

const stateOf = (r: ReverifyRec): ReverifyState => ({
  fresh: !r.stale,
  ...(r.stale ? {} : { until: new Date(Date.now() + 600_000).toISOString(), method: 'password' }),
  windowSeconds: 600,
  methods: r.methods,
  addresses: r.addresses,
  signin: r.signin,
})

// The refusal a high-risk request gets while the session is stale, or null.
export function stepUpRefusal(d: FixtureData, method: string, path: string, body: unknown): Refusal | null {
  const r = d.auth.reverify
  if (!r || !r.stale || !d.auth.signedIn || !isHighRisk(method, path, body, d)) return null
  return new Refusal(403, 'reverify_required', 'Verify yourself again to do this.', {
    methods: r.methods,
    signin: r.signin,
  })
}

// After a high-risk request that went through: stale again, when the data says so.
export function afterHighRisk(d: FixtureData, method: string, path: string, body: unknown, status: number): void {
  const r = d.auth.reverify
  if (r?.again && status < 300 && isHighRisk(method, path, body, d)) r.stale = true
}

const need = (a: AuthData): ReverifyRec => {
  if (!a.reverify) a.reverify = reverifyData({ stale: false })
  return a.reverify
}

export const reverifyRoutes: Route[] = [
  ['GET', '/api/session/reverify', (c) => stateOf(need(c.data.auth))],
  [
    'POST',
    '/api/session/reverify/password',
    (c) => {
      const r = need(c.data.auth)
      if (c.body.password === 'slow')
        return reply(429, { error: 'rate_limited', message: 'Too many tries.' }, { 'Retry-After': '20' })
      if (!c.body.password || c.body.password === 'wrong') throw new Refusal(403, 'reverify_failed')
      r.stale = false
      return stateOf(r)
    },
  ],
  [
    'POST',
    '/api/session/reverify/passkey/begin',
    () => ({ ceremony: 'reverify', options: { publicKey: { challenge: 'AAAA', rpId: 'localhost', timeout: 60000 } } }),
  ],
  [
    'POST',
    '/api/session/reverify/passkey/finish',
    (c) => {
      const r = need(c.data.auth)
      r.stale = false
      return stateOf(r)
    },
  ],
  [
    'POST',
    '/api/session/reverify/email/begin',
    (c) => {
      const r = need(c.data.auth)
      const to = c.body.address || r.addresses[0]
      if (!to) throw new Refusal(409, 'no_verified_email')
      r.tries = 0
      c.data.sent.mail.push({ to, kind: 'reverify_code', code: r.code })
      return reply(202, { sent: true, address: to, expires: new Date(Date.now() + 600_000).toISOString() })
    },
  ],
  [
    'POST',
    '/api/session/reverify/email/finish',
    (c) => {
      const r = need(c.data.auth)
      if (c.body.code !== r.code || r.tries >= 5) {
        r.tries++
        throw new Refusal(403, 'reverify_failed')
      }
      r.stale = false
      return stateOf(r)
    },
  ],
]
