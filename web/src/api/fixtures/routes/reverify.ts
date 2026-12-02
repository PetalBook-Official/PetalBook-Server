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

// The routes the real server asks for a fresh session (the pinned list of the Go tests), by method and path.
const HIGH_RISK: [string, RegExp, (body: any) => boolean][] = [
  ['POST', /^\/api\/account\/password$/, () => true],
  ['POST', /^\/api\/account\/passkeys\/(begin|finish)$/, () => true],
  ['DELETE', /^\/api\/account\/passkeys\/[^/]+$/, () => true],
  ['POST', /^\/api\/account\/emails(\/primary)?$/, () => true],
  ['DELETE', /^\/api\/account\/emails\/[^/]+$/, () => true],
  ['POST', /^\/api\/account\/tokens$/, () => true],
  ['PATCH', /^\/api\/account$/, (b) => typeof b?.email === 'string'],
  ['POST', /^\/api\/account\/links\/[^/]+\/start$/, (b) => b?.purpose === 'signin' || b?.purpose === undefined],
  ['DELETE', /^\/api\/account\/links\/[^/]+$/, () => true],
  ['POST', /^\/api\/oauth\/consent$/, (b) => b?.approve === true],
  ['PUT', /^\/api\/admin\/tenants\/[^/]+\/members\/[^/]+\/emergency$/, () => true],
  ['DELETE', /^\/api\/admin\/tenants\/[^/]+\/(providers|domains)\/[^/]+$/, () => true],
]

export const isHighRisk = (method: string, path: string, body: unknown): boolean =>
  HIGH_RISK.some(([m, re, when]) => m === method && re.test(path) && when(body))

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
  if (!r || !r.stale || !d.auth.signedIn || !isHighRisk(method, path, body)) return null
  return new Refusal(403, 'reverify_required', 'Verify yourself again to do this.', {
    methods: r.methods,
    signin: r.signin,
  })
}

// After a high-risk request that went through: stale again, when the data says so.
export function afterHighRisk(d: FixtureData, method: string, path: string, body: unknown, status: number): void {
  const r = d.auth.reverify
  if (r?.again && status < 300 && isHighRisk(method, path, body)) r.stale = true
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
