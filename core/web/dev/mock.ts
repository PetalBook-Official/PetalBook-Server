// Dev-only API for UI work, served by Vite on the fixtures (src/api/fixtures). Enabled by `npm run dev:mock`
// (vite --mode mock); never imported by a production build. Pages render, lists page, and forms save and read back;
// the server's behaviour (refusals, drafts that commit themselves, quotas) is the real server's, reached with
// `npm run dev` against `serve`. Data lives in memory and is reset on restart. MOCK_DELAY_MS adds latency to every call.
import type { IncomingMessage, ServerResponse } from 'node:http'
import type { Plugin } from 'vite'
import { seedAdminDemo } from '../src/api/fixtures/data/adminDemo.ts'
import { homeClean } from '../src/api/fixtures/data/home.ts'
import { addNotification, addProblems, approveApp, withAuthorizationServer } from '../src/api/fixtures/data/area.ts'
import { githubInstallations, githubPendingClaims, githubProvider } from '../src/api/fixtures/data/connections.ts'
import { sharedSpace, type FixtureData, type FixtureOptions } from '../src/api/fixtures/data/model.ts'
import { INVITE_TOKEN, MEMBER_PERMISSIONS, MOCK_ADMIN, SETUP_TOKEN } from '../src/api/fixtures/data/people.ts'
import { addGroup, addPerson } from '../src/api/fixtures/data/scenes.ts'
import { reverifyData } from '../src/api/fixtures/routes/reverify.ts'
import { createFixtureServer } from '../src/api/fixtures/server.ts'
import type { ReverifyMethod } from '../src/api/types.ts'

// The body as bytes: an uploaded file must reach the server unchanged. JSON requests read the same bytes as text.
function readBody(req: IncomingMessage): Promise<Buffer> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = []
    req.on('data', (c: Buffer) => chunks.push(c))
    req.on('end', () => resolve(Buffer.concat(chunks)))
    req.on('error', reject)
  })
}

// MOCK_MODE picks what the fixtures play:
//   single (default)  one space, no sign-in, as `serve --space`
//   accounts          sign-in with the seeded administrator, an invite and two sign-in providers
//   setup             accounts mode with no user yet: the first-run page
// In accounts mode some more can be switched on, each by an environment variable:
//   MOCK_REMOTE=ok|offline|rewritten|error  the first space follows a remote repository in that state
//   MOCK_OAUTH=1     the server has an authorization server: a consent page to look at, and a connected app
//   MOCK_EMAILS=1    mail is on, an account may have several addresses, and the administrator has two
//   MOCK_ORGS=1      mail, tenants, registration and creating one's own organization are on; the administrator
//                    also administers two tenants of their own (the console's scope selector); the second one
//                    asks for a verification (a lock in the switcher, and the verification step)
//   MOCK_MANY_ORGS=1 with MOCK_ORGS: the administrator is in eight more organizations (ten, with the personal home eleven
//                    places: the switcher has a search box past eight), one of them with a long name. The log prints
//                    links to a space of Acme, Northwind (which asks for a verification) and the home: opened while the
//                    tab is in another organization, each moves the tab to its organization
//   MOCK_EMERGENCY=1 with MOCK_ORGS: the administrator is an emergency account of Acme and of Northwind (whose single
//                    sign-on is asked for: the verification step offers "Emergency access", which opens its administration
//                    for an hour, under a bar that says so); the first administrator of each is ready (has a passkey), the
//                    second administrator of Acme has no passkey (not ready)
//   MOCK_SCOPED=1    with MOCK_ORGS: the session is for Acme alone, as after a sign-in through its single sign-on (the
//                    scoped-session bar on top, and the rest of the account answering session_scoped); the page opens
//                    signed in, and "Sign in with your password" in the bar ends it for the full sign-in
//   MOCK_HOME=clean  the administration's home (/admin, and /admin/t/<id> in an organisation) has nothing wrong: no problem to
//                    act on, nobody near a limit, no sensitive action; without it the home has something wrong in every place
//   MOCK_TENANT_ADMIN=1  the administrator is a tenant administrator, not a site administrator
//   MOCK_NARROW_ROLE=1   with MOCK_MEMBER_ADMIN: the role in Acme only reads
//   MOCK_MEMBER_ADMIN=1  with MOCK_ORGS: a plain member who administers only Acme (the console opens in its scope)
//   MOCK_SSO_DOMAINS=1   two email domains routed to single sign-on: the sign-in page asks for the address first
//   MOCK_REVERIFY=passkey,password,email  the session is not fresh: each high-risk action (the password, a passkey, an
//                    address, a token, a linked sign-in, approving an app, an organisation's provider or domain) asks to
//                    verify again with those ways, and asks again after each one. `signin` alone is the way for someone
//                    whose way in is a provider. In the dialog: the code mailed is 123456, the password "wrong" is wrong
//                    and "slow" is a cool-down
//   MOCK_JOIN=1      Acme's registration mode is invite, and acme.example joins people to Acme at sign-up (3.6 d5); the waiting page
//                    of a request is /register/waiting#demo-join
export function optionsFromEnv(): FixtureOptions {
  const mode = process.env.MOCK_MODE ?? 'single'
  if (mode === 'single') return {}
  if (mode !== 'accounts' && mode !== 'setup')
    throw new Error(`MOCK_MODE must be single, accounts or setup, not ${mode}`)
  return {
    mode: 'accounts',
    setup: mode === 'setup',
    providers: [
      { slug: 'company', kind: 'oidc', name: '示例单点登录', order: 0 },
      { slug: 'campus', kind: 'saml', name: 'Campus login', order: 1 },
    ],
    invite: { token: INVITE_TOKEN, role: 'member' },
    ...(process.env.MOCK_SSO_DOMAINS === '1' ? { ssoDomains: SSO_DOMAINS } : {}),
    // The administration console has people, a group, a plan and a space to show; the settings have a shared space.
    data: mode === 'setup' ? undefined : seedAccounts,
  }
}

// MOCK_SSO_DOMAINS=1: two verified domains routed to an organisation's single sign-on, so the sign-in page asks for
// the address first: acme.example requires it, beta.example only offers it.
const SSO_DOMAINS: NonNullable<FixtureOptions['ssoDomains']> = {
  'acme.example': {
    slug: 'acme-entra',
    kind: 'oidc',
    name: 'Acme Entra ID',
    icon: 'preset:microsoft',
    start: '/api/auth/oidc/acme-entra/start',
    enforced: true,
  },
  'beta.example': {
    slug: 'beta-sso',
    kind: 'saml',
    name: 'Beta 单点登录',
    icon: '',
    start: '/api/auth/saml/beta-sso/start',
    enforced: false,
  },
}

// The spaces whose plain links the log prints (MOCK_MANY_ORGS), by organization.
const deepLinks: Record<string, string> = {}

const REMOTE_STATES = ['ok', 'offline', 'rewritten', 'error'] as const

// Accounts mode starts with something to look at in the settings: another person who shares a space with the
// administrator (and the notification of it), a group, GitHub set up on the server, and a space with a problem.
function seedAccounts(d: FixtureData) {
  seedAdminDemo(d)
  if (process.env.MOCK_HOME === 'clean') homeClean(d)
  const olive = addPerson(d, 'olive')
  const team = sharedSpace(d, 'editor', '团队')
  d.area.members[team.info.id] = [
    { userId: olive.id, role: 'owner' },
    { userId: d.auth.users[0].id, role: 'editor' },
  ]
  addNotification(d, 'invite', team.info.id, { space: '团队', role: 'editor', by: olive.name })
  addProblems(d, d.spaces[0].info, { no_id: 1 })
  addGroup(d, 'Engineering', [d.auth.users[0].id, olive.id])
  githubProvider(d, 'app')
  // The App installed on the administrator's own account, and on two GitHub organisations of an organisation.
  githubInstallations(d)
  githubPendingClaims(d)

  const remote = process.env.MOCK_REMOTE
  if (remote) {
    if (!(REMOTE_STATES as readonly string[]).includes(remote))
      throw new Error(`MOCK_REMOTE must be ${REMOTE_STATES.join(', ')}, not ${remote}`)
    const state = remote as (typeof REMOTE_STATES)[number]
    d.spaces[0].info.sync = state
    d.area.remotes[d.spaces[0].info.id] = {
      assets: null,
      remote: {
        url: 'https://example.test/notes.git',
        branch: 'main',
        provider: 'git',
        credential: { type: 'token', username: '' },
        state,
        lastSync: '2026-11-25T10:00:00Z',
        error: state === 'error' ? 'authentication failed' : '',
        errorCode: state === 'error' ? 'auth' : '',
        rewritten: state === 'rewritten' ? { lastGood: 'a1b2c3d', remote: 'e4f5a6b' } : null,
      },
    }
  }
  if (process.env.MOCK_OAUTH === '1') {
    withAuthorizationServer(d)
    approveApp(d, 'Notes helper')
    d.auth.consents.dev = {
      client: { name: 'Notes helper', id: 'https://client.example/', host: 'client.example' },
      redirectHost: 'client.example',
      punycode: false,
      scopes: ['read', 'write'],
      spaces: d.spaces.map((s) => ({
        id: s.info.id,
        name: s.info.name,
        permissions: s.info.permissions,
        personal: s.info.personal,
      })),
      user: { id: d.auth.users[0].id, name: d.auth.users[0].name },
    }
  }
  if (process.env.MOCK_EMAILS === '1') {
    d.auth.forgot = true
    d.features['accounts.multipleEmails'] = true
    Object.assign(d.auth.users[0], { email: 'admin@example.test', emailVerified: true })
    d.area.account.emails.push({
      email: 'work@example.test',
      primary: false,
      verified: false,
      created: '2026-11-01T00:00:00Z',
    })
  }
  if (process.env.MOCK_ORGS === '1') {
    d.auth.forgot = true
    d.auth.register = true
    d.auth.registerMode = 'open'
    d.auth.orgCreation = true
    for (const key of ['features.tenancy', 'features.orgCreation']) d.features[key] = true
    // What the administrator's verified address lets them join (Settings, Organizations): at once, by a request, and
    // through a single sign-on; and an invitation to Gamma that a signed-in person accepts as themself.
    d.auth.joinable = [
      {
        tenant: { id: '01TNGAMMA', slug: 'gamma', name: 'Gamma Labs' },
        domain: 'gamma.example',
        join: 'auto',
        request: null,
      },
      {
        tenant: { id: '01TNBETAX', slug: 'beta', name: 'Beta Corp' },
        domain: 'beta.example',
        join: 'request',
        request: null,
      },
      {
        tenant: { id: '01TNDELTA', slug: 'delta', name: 'Delta' },
        domain: 'delta.example',
        join: 'sso',
        request: null,
      },
    ]
    if (d.auth.invite) d.auth.invite.tenant = { id: '01TNGAMMA', slug: 'gamma', name: 'Gamma Labs' }
    const orgs: [string, string][] = [
      ['acme', 'Acme'],
      ['northwind', 'Northwind Traders International Holdings (Europe, Middle East and Africa)'],
    ]
    if (process.env.MOCK_MANY_ORGS === '1')
      orgs.push(
        ['harbor', 'Harbor Lights'],
        ['juniper', 'Juniper Studio'],
        ['kestrel', 'Kestrel Robotics'],
        ['lantern', 'Lantern Press'],
        ['meridian', 'Meridian Health Collaborative of Greater Metropolitan Areas'],
        ['nimbus', 'Nimbus Cloud'],
        ['orchid', '兰花实验室'],
        ['pioneer', 'Pioneer School'],
      )
    for (const [slug, name] of orgs) {
      const id = `01TN${slug.toUpperCase().padEnd(6, 'X').slice(0, 6)}`
      d.admin.tenants.push({ ...d.admin.tenants[0], id, slug, name, default: false, origin: 'admin' })
      d.admin.scopeTenants.push(id)
      // The organization's people are memberships of accounts of the personal home (3.7): an administrator first,
      // then a member who came in by an invitation, a viewer who is suspended, and so on.
      const roles = ['admin', 'member', 'viewer', 'member', 'member'] as const
      const vias = ['created', 'invite', 'domain', 'sso', 'request']
      d.admin.members[id] = d.auth.users.slice(0, 5).map((u, i) => ({
        userId: u.id,
        role: roles[i],
        via: vias[i],
        state: i === 2 ? 'suspended' : 'active',
        emergency: false,
        joined: `2026-11-0${i + 1}T09:00:00Z`,
      }))
      // Each organization has a space of its own: the switcher changes what the lists show (the personal home has
      // the administrator's own spaces, and nothing of an organization's).
      const own = sharedSpace(
        d,
        'owner',
        slug === 'acme' ? 'Acme 手册' : slug === 'northwind' ? 'Northwind 公告' : `${name} 笔记`,
      )
      own.tenant = id
      // A member of Acme's space holds its custom space role (the members page names it).
      if (slug === 'acme')
        d.area.members[own.info.id] = [
          { userId: d.auth.users[0]!.id, role: 'owner' },
          { userId: d.auth.users[2]!.id, role: '01JRACME03' },
        ]
      if (slug === 'acme' || slug === 'northwind') deepLinks[slug] = own.info.id
      // Acme has custom roles (the Roles page): two of its own and two of its spaces, one held by a member of its space.
      if (slug === 'acme') {
        d.features['features.customRoles'] = true
        const at = '2026-11-20T08:00:00Z'
        const make = (
          r: { name: string; scope: 'tenant' | 'space'; description: string; keys: string[]; people?: string[] },
          n: number,
        ) => ({
          id: `01JRACME0${n}`,
          scope: r.scope,
          name: r.name,
          description: r.description,
          keys: r.keys,
          created: at,
          updated: at,
          holders: (r.people ?? []).map((userId) => ({ kind: 'user' as const, id: userId, since: at })),
        })
        d.admin.roles[id] = [
          make(
            {
              name: '审计员 Auditors',
              scope: 'tenant',
              description: '读取审计日志和成员',
              keys: ['tenant.audit.read', 'tenant.users.read'],
              people: [d.auth.users[1]!.id],
            },
            1,
          ),
          make(
            {
              name: 'People and groups coordinator with a rather long name to see it cut',
              scope: 'tenant',
              description: '',
              keys: ['tenant.users.manage', 'tenant.groups.manage', 'tenant.invites.manage'],
            },
            2,
          ),
          make(
            {
              name: '版主 Moderator',
              scope: 'space',
              description: '编辑并管理成员，不改空间设置',
              keys: ['space.read', 'space.write', 'space.members.manage'],
            },
            3,
          ),
          make({ name: 'Commenter', scope: 'space', description: '', keys: ['space.read'] }, 4),
        ]
      }
      // Two people asked to join Acme by an address on its domain: the members page says they wait.
      if (slug === 'acme')
        d.admin.joinRequests[id] = ['bo.li', 'carla.ng'].map((username, i) => ({
          id: `01JRWAIT0${i + 1}`,
          username,
          name: username,
          email: `${username}@acme.example`,
          domain: 'acme.example',
          state: 'pending' as const,
          created: '2026-11-30T08:00:00Z',
          expires: '2026-12-30T08:00:00Z',
          decidedAt: null,
          decidedBy: null,
          user: null,
        }))
      // The second one requires its single sign-on: the switcher shows a lock, and choosing it the verification step.
      if (slug === 'northwind')
        d.auth.gates = {
          [id]: {
            code: 'tenant_sso_required',
            methods: ['sso', 'passkey'],
            start: '/api/auth/oidc/northwind-sso/start',
            provider: 'Northwind ID',
            ...(process.env.MOCK_EMERGENCY === '1' ? { emergency: true } : {}),
          },
        }
      if (process.env.MOCK_EMERGENCY === '1') {
        d.admin.members[id]![0]!.emergency = true
        // The emergency administrator is ready (an administrator with a passkey): that is what the switch is for.
        d.auth.users[0]!.passkeys = 1
        // A second administrator, who has no passkey: designating them is refused (not ready).
        if (slug === 'acme') {
          d.admin.members[id]![1]!.role = 'admin'
          d.auth.users[1]!.passkeys = 0
        }
      }
    }
  }
  if (process.env.MOCK_SCOPED === '1') {
    if (process.env.MOCK_ORGS !== '1') throw new Error('MOCK_SCOPED needs MOCK_ORGS=1')
    const acme = d.admin.tenants.find((tn) => tn.slug === 'acme')
    if (!acme) throw new Error('MOCK_SCOPED: no Acme to scope the session to')
    // Signed in already, through Acme's single sign-on: the session is for Acme alone until the person signs in fully.
    d.auth.signedIn = d.auth.users[0]!.id
    d.auth.scoped = acme.id
    // What the session may do is Acme's alone: its administrator, with nothing of the whole site.
    const me = d.auth.users[0]!
    me.siteAdmin = false
    me.permissions = (me.permissions ?? []).filter((k) => !k.startsWith('site.'))
    d.admin.scopeTenants = [acme.id]
  }
  if (process.env.MOCK_REVERIFY) {
    const methods = process.env.MOCK_REVERIFY.split(',').filter((m): m is ReverifyMethod =>
      ['passkey', 'password', 'email', 'signin'].includes(m),
    )
    if (methods.length === 0) throw new Error('MOCK_REVERIFY is a list of passkey, password, email and signin')
    d.auth.forgot = true
    d.features['accounts.multipleEmails'] = true
    Object.assign(d.auth.users[0], { email: 'admin@example.test', emailVerified: true })
    d.auth.reverify = reverifyData({
      methods,
      again: true,
      signin: methods.includes('signin')
        ? [{ slug: 'company', name: '示例单点登录', start: '/api/auth/oidc/company/start' }]
        : [],
    })
  }
  if (process.env.MOCK_JOIN === '1') {
    d.auth.forgot = true
    d.auth.joinDomains['acme.example'] = { mode: 'request', tenant: { slug: 'acme', name: 'Acme' } }
    d.auth.joinWaiting['demo-join'] = {
      state: 'pending',
      tenant: { slug: 'acme', name: 'Acme Corporation International (Asia Pacific)' },
      username: 'margaret.oconnor-whitfield',
      email: 'margaret.oconnor-whitfield@engineering.acme.example',
      created: '2026-11-27T08:00:00Z',
      expires: '2026-12-27T08:00:00Z',
      decidedAt: null,
    }
  }
  if (process.env.MOCK_MEMBER_ADMIN === '1') {
    const me = d.auth.users[0]
    me.siteAdmin = false
    me.role = 'member'
    me.permissions = MEMBER_PERMISSIONS
    d.admin.scopeTenants = d.admin.scopeTenants.filter((id) => id.includes('ACME'))
    if (process.env.MOCK_NARROW_ROLE === '1')
      for (const id of d.admin.scopeTenants) d.admin.scopeKeys[id] = ['tenant.settings.read', 'tenant.users.read']
  }
  if (process.env.MOCK_TENANT_ADMIN === '1') {
    const me = d.auth.users[0]
    me.siteAdmin = false
    me.permissions = (me.permissions ?? []).filter((k) => !k.startsWith('site.'))
  }
}

export function mockApi(): Plugin {
  const options = optionsFromEnv()
  const fx = createFixtureServer(options)
  const delay = Number(process.env.MOCK_DELAY_MS ?? 0)
  return {
    name: 'petalbook-mock-api',
    configureServer(vite) {
      // The fixtures stand in for the server's log: where to start in each mode.
      vite.httpServer?.once('listening', () => {
        const origin = vite.resolvedUrls?.local[0]?.replace(/\/$/, '') ?? ''
        if (options.mode !== 'accounts') return
        if (options.setup) console.log(`[mock] first run: ${origin}/setup#${SETUP_TOKEN}`)
        else {
          console.log(
            `[mock] sign in as ${MOCK_ADMIN.username} / ${MOCK_ADMIN.password}; invite link: ${origin}/invite#${INVITE_TOKEN}`,
          )
          if (process.env.MOCK_OAUTH === '1') console.log(`[mock] consent page: ${origin}/oauth/consent?req=dev`)
          if (process.env.MOCK_ORGS === '1')
            console.log(
              `[mock] a plain link to a space of another organization: ${origin}/s/${deepLinks.acme} (Acme), ${origin}/s/${deepLinks.northwind} (Northwind, which asks for a verification); an address of one: ${origin}/o/acme/, one that is not theirs: ${origin}/o/nowhere/`,
            )
        }
      })
      vite.middlewares.use(async (req: IncomingMessage, res: ServerResponse, next) => {
        if (!req.url?.startsWith('/api/')) return next()
        const body = await readBody(req)
        if (delay > 0) await new Promise((r) => setTimeout(r, delay))
        const headers = new Headers()
        for (const [k, v] of Object.entries(req.headers)) if (typeof v === 'string') headers.set(k, v)
        const out = fx.handle(req.method ?? 'GET', req.url, body.toString('utf8'), headers, new Uint8Array(body))
        res.statusCode = out.status
        for (const [k, v] of Object.entries(out.headers ?? {})) res.setHeader(k, v)
        if (out.bytes) return res.end(Buffer.from(out.bytes))
        if (out.status === 204 || out.status === 303) return res.end()
        res.setHeader('Content-Type', 'application/json; charset=utf-8')
        res.end(JSON.stringify(out.body))
      })
    },
  }
}
