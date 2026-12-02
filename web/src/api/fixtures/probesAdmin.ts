// The calls that check the administration routes against the recorded shapes (shapes.test.ts): each route called the
// way the console calls it, on data that has something in it. The seed is added to the server first.

import { sharedSpace } from './data/model.ts'
import type { FixtureServer } from './server.ts'
import { newDomain } from './routes/admin.ts'

// What the contract suite does not record, and why.
export const ADMIN_UNRECORDED: Record<string, string> = {
  // Custom roles (3.7): no contract case makes a role yet (the Go API tests do).
  'GET /api/admin/tenants/{}/roles 200': 'no contract case lists roles yet (the Go API tests do)',
  'POST /api/admin/tenants/{}/roles 201': 'no contract case makes a role yet (the Go API tests do)',
  'GET /api/admin/tenants/{}/roles/{} 200': 'no contract case reads a role yet (the Go API tests do)',
  'PATCH /api/admin/tenants/{}/roles/{} 200': 'no contract case changes a role yet (the Go API tests do)',
  'GET /api/spaces/default/roles 200': 'the contract server has no organization, so no space role to offer',
  'GET /api/admin/tenants/{}/members 200':
    'no contract case lists an organisation members page yet (the Go API tests do)',
  'PATCH /api/admin/tenants/{}/members/{} 200': 'no contract case changes a membership yet (the Go API tests do)',
  'PUT /api/admin/tenants/{}/members/{}/emergency 200':
    'no contract case designates an emergency account yet (the Go API tests do)',
  'GET /api/users/{}/passkeys 200': 'the suite has no person with a passkey',
  'POST /api/users/{}/password-reset 200': 'needs mail',
  'GET /api/admin/tenants/{}/overview 200': 'no contract case reads a tenant overview yet',
  'GET /api/admin/groups/{}/spaces 200': 'no contract case reads a group spaces list yet',
  'POST /api/admin/groups/{}/members/batch 200': 'no contract case adds people to a group in a batch yet',
  'PUT /api/admin/mail 200': 'needs mail',
  'POST /api/admin/mail/test 200': 'needs mail',
  'POST /api/admin/tenants/{}/mail/test 200': 'needs a mail server',
  'POST /api/admin/tenants/{}/captcha/test 200': 'needs a captcha provider',
  'PUT /api/admin/tenants/{}/storage/target 200': 'needs a GitHub installation',
  'POST /api/admin/tenants/{}/storage/target/check 200': 'needs a GitHub installation',
  'DELETE /api/admin/tenants/{}/storage/target 204': 'needs a GitHub installation',
  'POST /api/admin/tenants/{}/daily/try 200': 'needs an interface to ask',
  'GET /api/admin/security 200': 'no contract case reads the sign-in security yet',
  'PUT /api/admin/security 200': 'needs a captcha',
  'GET /api/admin/providers 200': 'needs a provider',
  'POST /api/admin/providers 201': 'needs a provider',
  'PATCH /api/admin/providers/other 200': 'needs a provider',
  'POST /api/admin/providers/company/check 200': 'needs a provider',
  'POST /api/admin/providers/company/test 200': 'needs a provider',
  'GET /api/admin/providers/company/test 200': 'needs a provider',
  'GET /api/admin/grants 200': 'needs an authorization client',
  'POST /api/admin/domains/{}/assign 200': 'needs a domain verified by DNS',
  'POST /api/admin/tenants/{}/join-requests/{}/approve 200': 'needs mail and a domain verified by DNS',
  'POST /api/admin/tenants/{}/join-requests/{}/deny 200': 'needs mail and a domain verified by DNS',
  'POST /api/admin/tenants/{}/providers 201': 'needs a provider',
  'GET /api/admin/tenants/{}/providers/{} 200': 'needs a provider',
  'PATCH /api/admin/tenants/{}/providers/{} 200': 'needs a provider',
  'POST /api/admin/tenants/{}/providers/{}/check 200': 'needs a provider',
  'POST /api/admin/tenants/{}/providers/{}/test 200': 'needs a provider',
  'GET /api/admin/tenants/{}/providers/{}/test 200': 'needs a provider',
  'DELETE /api/admin/tenants/{}/providers/{} 204': 'needs a provider',

  'PUT /api/admin/daily/providers/hitokoto 200': 'no contract case changes a provider yet',

  // Joining and leaving organizations as an account that exists (3.7 part 8): the contract server has one account
  // and no organization, no verified domain and no mail; the Go API tests make them.
  'GET /api/account/joinable 200': 'needs a domain verified by DNS (the Go API tests make one)',
  'POST /api/join-requests 201': 'needs a domain verified by DNS (the Go API tests make one)',
  'POST /api/join-requests 202': 'needs a domain verified by DNS (the Go API tests make one)',
  'DELETE /api/account/join-requests/{} 204': 'needs a request to join, which needs a verified domain',
  'POST /api/account/invites/accept 201': 'needs an organization with an invitation (the Go API tests make one)',
  'POST /api/tenants 201': 'needs mail and tenancy, which the contract server has not',
  'GET /api/account/tenants/{}/leave 200': 'needs an organization the person is in (the Go API tests make one)',
  'DELETE /api/account/tenants/{} 204': 'needs an organization the person is in (the Go API tests make one)',
  'GET /api/admin/tenants/{}/members/{}/removal 200': 'no contract case reads the plan of removing a member yet',
}

type Call = [method: string, path: string, body?: unknown | (() => unknown)]

export function adminProbes(fx: FixtureServer): Call[] {
  const d = fx.data
  const at = '2026-11-20T08:00:00Z'
  // A second person with a sign-in, a linked sign-in and a passkey, a group, a plan, a tenant, a token and a grant.
  d.auth.users.push({
    ...d.auth.users[0],
    id: '01FXDAVE01',
    username: 'dave',
    name: '戴夫',
    role: 'member',
    siteAdmin: false,
    password: 'x',
  })
  d.admin.people['01FXDAVE01'] = {
    sessions: [{ id: 's1', userAgent: 'Firefox', method: 'password', created: at, lastUsed: at }],
    links: [
      {
        id: 'i1',
        providerId: 'company',
        provider: 'Company',
        slug: 'company',
        kind: 'oidc',
        label: 'dave@company',
        signin: true,
        created: at,
      },
    ],
    passkeys: [{ id: 'k1', name: 'Key', created: at, lastUsed: null, synced: false }],
  }
  d.admin.groups.push({
    id: '01GPONE001',
    name: '编辑',
    description: '',
    source: 'local',
    people: 0,
    spaces: 0,
    mappedFrom: [],
    created: at,
    updated: at,
    members: [d.auth.users[0].id],
    spaceRefs: [{ id: 'default', name: '我的笔记', role: 'editor', permissions: ['read', 'write'] }],
  })
  d.admin.tenants.push({
    ...d.admin.tenants[0],
    id: '01TNTWO001',
    slug: 'team',
    name: 'Team',
    default: false,
    origin: 'admin',
  })
  d.admin.tokens.push({
    id: '01TK000001',
    needsRemake: false,
    name: 'script',
    prefix: 'pb_abc',
    access: 'read',
    spaces: [],
    tenant: '0000000000',
    created: at,
    expires: '2027-01-01T00:00:00Z',
    lastUsed: null,
    revoked: null,
    state: 'active',
    owner: { id: d.auth.users[0].id, username: d.auth.users[0].username, name: d.auth.users[0].name },
  })
  d.admin.grants.push({
    id: '01GR000001',
    needsRemake: false,
    client: { name: 'app', id: 'https://app.example/' },
    access: 'read',
    spaces: [],
    created: at,
    lastUsed: null,
    owner: { id: d.auth.users[0].id, username: d.auth.users[0].username, name: d.auth.users[0].name },
  })
  d.admin.providers.push({
    id: 'company',
    owner: 'site',
    slug: 'company',
    kind: 'oidc',
    class: 'sso',
    template: '',
    name: 'Company',
    icon: '',
    enabled: true,
    order: 1,
    mergeVerifiedEmail: false,
    tenant: '0000000000',
    tenants: 'all',
    domains: [],
    groups: { enabled: false, claim: '', missing: 'keep', map: [], allow: [] },
    oidc: {
      issuer: 'https://idp.example',
      clientId: 'c',
      hasSecret: true,
      scopes: ['openid'],
      redirectUrl: '',
    },
    status: { ok: true, checked: at, message: '' },
    people: 0,
    created: at,
    updated: at,
  })
  // A tenant's own provider (3.6 d3), as its administrators' POST makes one.
  d.admin.providers.push({
    ...d.admin.providers[d.admin.providers.length - 1],
    id: '01SSPROBE1',
    owner: '01TNTWO001',
    slug: 'team-sso',
    name: 'Two SSO',
    tenant: '01TNTWO001',
    tenants: null,
  })
  const extra = sharedSpace(d, 'editor').info.id
  const me = { id: d.auth.users[0].id, username: d.auth.users[0].username }
  d.admin.invites.push({
    id: 'IVSEED',
    role: 'member',
    created: at,
    expires: at,
    createdBy: me.username,
    tenant: '0000000000',
  })
  for (const id of ['RCSEED1', 'RCSEED2'])
    d.admin.recycle.push({
      id,
      kind: 'space',
      tenant: '0000000000',
      space: { id: 'gone', name: '旧空间', personal: false },
      user: null,
      with: [],
      bytes: 0,
      deletedAt: at,
      deletedBy: me,
      purgeAt: at,
      reason: '',
      state: 'ready',
      job: null,
      restorable: true,
      problems: [],
    })
  d.admin.exports.push({
    id: 'EXSEED',
    tenant: '0000000000',
    madeBy: me,
    spaces: [{ space: 'default', name: '我的笔记', spaceId: 'default', open: true }],
    history: false,
    state: 'ready',
    warnings: [],
    bytes: 0,
    created: at,
    expires: at,
    total: 1,
    done: 1,
    bytesDone: 0,
  })
  d.admin.jobs.push({
    id: 'JBSEED',
    kind: 'bulk',
    subject: '',
    action: 'disable_spaces',
    state: 'done',
    total: 1,
    done: 1,
    bytesTotal: 0,
    bytesDone: 0,
    failed: [],
    error: '',
    created: at,
    updated: at,
    expires: null,
    madeBy: me,
  })
  d.spaces[0].checks.push({
    kind: 'no_id',
    path: 'Notes/x.md',
    id: d.spaces[0].pages[0].id,
    message: 'no id',
    rev: 'r1',
    detail: {},
    fix: 'add_id',
  })
  const S = `/api/admin/spaces/${extra}`
  const U = '/api/users/01FXDAVE01'
  const T = '/api/admin/tenants/01TNTWO001'

  d.admin.members['01TNTWO001'] = [
    {
      userId: '01FXDAVE01',
      role: 'member',
      via: 'invite',
      state: 'active',
      emergency: false,
      joined: '2026-01-01T00:00:00Z',
    },
    // The signed-in person is in it too, by its domain: the account's own routes of leaving it.
    {
      userId: d.auth.users[0].id,
      role: 'member',
      via: 'domain',
      state: 'active',
      emergency: false,
      joined: '2026-01-02T00:00:00Z',
    },
  ]
  // What the person may join, one of which they asked to already; the invitation, once it names an organization.
  d.auth.joinable = [
    { tenant: { id: '01TNGAMMA', slug: 'gamma', name: 'Gamma' }, domain: 'gamma.example', join: 'auto', request: null },
    { tenant: { id: '01TNBETAX', slug: 'beta', name: 'Beta' }, domain: 'beta.example', join: 'request', request: null },
    {
      tenant: { id: '01TNEPSIL', slug: 'epsilon', name: 'Epsilon' },
      domain: 'epsilon.example',
      join: 'request',
      request: { id: 'JR1', state: 'pending', created: at, expires: '2026-12-20T08:00:00Z' },
    },
  ]
  const G = '/api/admin/groups/01GPONE001'
  // Two custom roles of that organization, one of each level, and a space of it that offers its roles.
  d.admin.roles['01TNTWO001'] = [
    {
      id: '01JRPROBE1',
      scope: 'tenant',
      name: 'Auditors',
      description: 'Reads the audit log',
      keys: ['tenant.audit.read', 'tenant.users.read'],
      created: at,
      updated: at,
      holders: [{ kind: 'user', id: '01FXDAVE01', since: at }],
    },
    {
      id: '01JRPROBE2',
      scope: 'space',
      name: 'Moderator',
      description: '',
      keys: ['space.read', 'space.write', 'space.members.manage'],
      created: at,
      updated: at,
      holders: [],
    },
    {
      id: '01JRPROBE3',
      scope: 'space',
      name: 'Reader plus',
      description: '',
      keys: ['space.read'],
      created: at,
      updated: at,
      holders: [],
    },
  ]
  const R = `${T}/roles`
  return [
    // the check page
    ['GET', '/api/spaces/default/checks'],
    ['POST', '/api/spaces/default/checks/fix', { kind: 'no_id', path: 'Notes/x.md', baseRev: 'r1' }],
    ['GET', '/api/users'],
    ['GET', U],
    ['PATCH', U, { name: '戴夫' }],
    ['GET', `${U}/memberships`],
    ['GET', `${U}/sessions`],
    ['GET', `${U}/links`],
    ['GET', `${U}/passkeys`],
    ['DELETE', `${U}/passkeys/k1`],
    ['DELETE', `${U}/links/i1`],
    ['DELETE', `${U}/sessions/s1`],
    ['DELETE', `${U}/sessions`],
    ['POST', `${U}/password`, { password: 'a-long-password' }],
    ['POST', `${U}/password-reset`, {}],
    ['GET', `${T}/members`],
    ['GET', `${T}/members/01FXDAVE01/removal`],
    [
      'PUT',
      `${T}/members/01FXDAVE01/emergency`,
      () => {
        // A ready administrator, and the confirmation of what is done to them.
        const m = d.admin.members['01TNTWO001']!.find((x) => x.userId === '01FXDAVE01')!
        m.role = 'admin'
        m.state = 'active'
        d.auth.users.find((u) => u.id === '01FXDAVE01')!.passkeys = 1
        const ask = { action: 'set_emergency', tenant: '01TNTWO001', users: ['01FXDAVE01'], emergency: true }
        const plan = fx.handle('POST', '/api/admin/confirm', JSON.stringify(ask))
        return { emergency: true, confirm: (plan.body as { confirm: string }).confirm }
      },
    ],
    // custom roles and who holds them
    ['GET', R],
    ['GET', `${R}?level=space`],
    ['POST', R, { scope: 'tenant', name: 'Helpers', description: '', keys: ['tenant.groups.read'] }],
    ['POST', R, { scope: 'space', name: 'Writers', keys: ['space.read', 'space.write'] }],
    ['GET', `${R}/01JRPROBE1`],
    ['GET', `${R}/01JRPROBE2`],
    ['PATCH', `${R}/01JRPROBE1`, { description: 'Reads the log', keys: ['tenant.audit.read'] }],
    ['PUT', `${R}/01JRPROBE1/holders/group/01GPONE001`],
    ['DELETE', `${R}/01JRPROBE1/holders/group/01GPONE001`],
    ['DELETE', `${R}/01JRPROBE3`],
    ['GET', '/api/spaces/default/roles'],
    ['GET', '/api/account/joinable'],
    ['POST', '/api/join-requests', { tenant: 'gamma' }],
    ['POST', '/api/join-requests', { tenant: 'beta' }],
    ['DELETE', '/api/account/join-requests/JR1'],
    [
      'POST',
      '/api/account/invites/accept',
      () => {
        d.auth.invite = { token: 'inv', role: 'member', tenant: { id: '01TNZETA01', slug: 'zeta', name: 'Zeta' } }
        return { token: 'inv' }
      },
    ],
    [
      'POST',
      '/api/tenants',
      () => {
        d.auth.orgCreation = true
        return { name: 'Mine', slug: 'mine' }
      },
    ],
    ['GET', '/api/account/tenants/01TNTWO001/leave'],
    ['DELETE', '/api/account/tenants/01TNTWO001', {}],
    ['PATCH', `${T}/members/01FXDAVE01`, { state: 'suspended' }],
    ['DELETE', `${T}/members/01FXDAVE01`],
    ['GET', '/api/invites'],
    ['POST', '/api/invites', { role: 'member' }],
    ['POST', '/api/admin/users', { username: 'erin', name: 'Erin', email: 'erin@example.test', role: 'member' }],
    ['DELETE', '/api/invites/IVSEED'],
    ['GET', '/api/admin/users/01FXDAVE01/deletion'],
    ['POST', '/api/admin/users/01FXDAVE01/view-as', { reason: 'a report' }],
    ['DELETE', '/api/admin/users/01FXDAVE01/view-as'],
    ['GET', '/api/admin/spaces'],
    ['GET', `${S}`],
    ['PUT', `${S}/storage`, { pin: true }],
    ['POST', `${S}/transfer`, { userId: '01FXDAVE01' }],
    ['POST', `${S}/takeover`, { reason: 'a report' }],
    ['POST', `${S}/evict`],
    ['POST', `${S}/disable`],
    ['POST', `${S}/enable`],
    ['GET', `${S}/deletion`],
    ['POST', `${S}/view`, { reason: 'a report' }],
    ['DELETE', `${S}/view`],
    ['GET', '/api/admin/status'],
    ['GET', '/api/admin/permissions'],
    ['GET', '/api/admin/scopes'],
    ['GET', '/api/admin/storage'],
    ['GET', '/api/admin/storage/people'],
    ['GET', '/api/admin/storage/people/01FXDAVE01'],
    ['GET', '/api/admin/usage'],
    ['POST', `${S}/size`],
    ['POST', '/api/admin/confirm', { action: 'pin', spaces: ['default'] }],
    [
      'POST',
      '/api/admin/bulk',
      () => ({
        confirm: fx.call('POST', '/api/admin/confirm', { action: 'disable_spaces', spaces: ['default'] }).body.confirm,
      }),
    ],
    ['GET', '/api/admin/jobs/JBSEED'],
    ['GET', '/api/admin/jobs'],
    ['GET', '/api/admin/jobs?kind=export'],
    ['POST', '/api/admin/exports', { spaces: ['default'] }],
    ['GET', '/api/admin/exports'],
    ['DELETE', '/api/admin/exports/EXSEED'],
    ['DELETE', S, { reason: 'tidy' }],
    ['GET', '/api/admin/recycle'],
    ['POST', '/api/admin/recycle/RCSEED1/restore'],
    ['DELETE', '/api/admin/recycle/RCSEED2?confirm=x'],
    ['GET', '/api/admin/tenants'],
    ['POST', '/api/admin/tenants', { slug: 'third', name: 'Third' }],
    ['GET', T],
    ['GET', `${T}/overview`],
    ['PATCH', T, { name: 'Team' }],
    ['PUT', `${T}/plan`, { plan: null }],
    ['GET', `${T}/settings`],
    ['PUT', `${T}/settings/quota.people`, { siteRule: { value: 7 } }],
    // As the contract suite can: nothing is published (no DNS), so a check finds nothing and nothing is verified.
    ['POST', `${T}/domains`, { domain: 'probe.example' }],
    ['POST', `${T}/domains`, { domain: 'other.example' }],
    ['GET', `${T}/domains`],
    ['POST', `${T}/domains/probe.example/verify`],
    ['POST', `${T}/domains/probe.example/code`],
    ['PATCH', `${T}/domains/probe.example`, { restrictOrgs: true }],
    ['GET', `${T}/domains`],
    ['GET', '/api/admin/domains'],
    // Requests to join by domain (3.6 d5): the contract suite cannot make one (no mail, no DNS), so only the empty
    // list is recorded; the two waiting here are made as a confirmed sign-up makes them.
    [
      'GET',
      `${T}/join-requests`,
      () => {
        const one = (id: string, username: string) => ({
          id,
          username,
          name: username,
          email: `${username}@probe.example`,
          domain: 'probe.example',
          state: 'pending' as const,
          created: at,
          expires: at,
          decidedAt: null,
          decidedBy: null,
          user: null,
        })
        d.admin.joinRequests['01TNTWO001'] = [one('01JRPROBE1', 'joiner'), one('01JRPROBE2', 'asker')]
        return undefined
      },
    ],
    ['POST', `${T}/join-requests/01JRPROBE1/approve`, {}],
    ['POST', `${T}/join-requests/01JRPROBE2/deny`, {}],
    ['GET', `${T}/join-requests?state=all`],
    // Only a verified domain moves; the contract suite cannot verify one, so it is made verified here, just before.
    [
      'POST',
      '/api/admin/domains/held.example/assign',
      () => {
        d.admin.domains['01TNTWO001'].push({
          ...newDomain('held.example', at, at),
          state: 'verified',
          verifiedAt: at,
          nextCheckAt: at,
        })
        return { tenant: '0000000000' }
      },
    ],
    // A tenant's own single sign-on (3.6 d3): the contract suite has no identity provider, so only the list and the
    // routing of a domain to none are recorded.
    ['GET', `${T}/providers`],
    [
      'POST',
      `${T}/providers`,
      { slug: 'team-new', kind: 'oidc', name: 'New', oidc: { issuer: 'https://idp.example', clientId: 'c' } },
    ],
    ['GET', `${T}/providers/01SSPROBE1`],
    ['PATCH', `${T}/providers/01SSPROBE1`, { name: 'Two' }],
    ['POST', `${T}/providers/01SSPROBE1/check`],
    ['POST', `${T}/providers/01SSPROBE1/test`, { return: '/admin/t/01TNTWO001/settings/signin' }],
    ['GET', `${T}/providers/01SSPROBE1/test`],
    ['PATCH', `${T}/domains/probe.example`, { provider: null }],
    ['DELETE', `${T}/providers/01SSPROBE1`],
    ['DELETE', `${T}/domains/probe.example`],
    ['GET', `${T}/secrets`],
    ['PUT', `${T}/secrets/mail.password`, { value: 'x' }],
    ['DELETE', `${T}/secrets/mail.password`],
    // A tenant's own mail server (3.6): the contract suite records the settings; it cannot reach a mail server.
    ['GET', `${T}/mail`],
    [
      'PUT',
      `${T}/mail`,
      {
        enabled: false,
        host: 'smtp.example.com',
        port: 587,
        security: 'starttls',
        username: 'bot',
        password: 'x',
        from: 'hello@two.example',
      },
    ],
    ['POST', `${T}/mail/test`, { to: 'me@example.test' }],
    ['DELETE', `${T}/mail`],
    // A tenant's own captcha provider (3.6): the contract suite records the settings; it cannot reach a provider.
    ['GET', `${T}/captcha`],
    ['PUT', `${T}/captcha`, { enabled: false, provider: 'turnstile', siteKey: '1x00', secret: 'x' }],
    ['POST', `${T}/captcha/test`, { token: 'x' }],
    ['DELETE', `${T}/captcha`],
    // A tenant's storage target (3.6): the contract suite has no GitHub App, so only the empty answer is recorded.
    ['GET', `${T}/storage/target`],
    ['PUT', `${T}/storage/target`, { kind: 'github', installation: 5001, prefix: 'n-' }],
    ['POST', `${T}/storage/target/check`],
    ['DELETE', `${T}/storage/target`],
    // A tenant's own daily text interfaces (3.6): the contract suite records the settings; it asks no interface.
    ['GET', `${T}/daily`],
    [
      'PUT',
      `${T}/daily/apis/quotes`,
      {
        id: 'quotes',
        name: 'Quotes',
        lang: 'en',
        url: 'https://example.org/q',
        text: 'q',
        source: '',
        author: '',
        link: '',
        refresh: 'daily',
        refreshMinutes: 0,
        skipNew: true,
        rps: 1,
        enabled: true,
        headers: [{ name: 'X-Api-Key', value: 'x' }],
      },
    ],
    ['PUT', `${T}/daily/providers/hitokoto`, { enabled: true }],
    ['POST', `${T}/daily/try`, { api: {}, lang: 'en', date: '2026-11-20' }],
    ['DELETE', `${T}/daily/apis/quotes`],
    ['DELETE', '/api/admin/tenants/01TNTWO001'],
    ['GET', '/api/admin/secrets'],
    ['PUT', '/api/admin/secrets/mail.password', { value: 'x' }],
    ['DELETE', '/api/admin/secrets/mail.password'],
    ['GET', '/api/admin/settings'],
    ['PUT', '/api/admin/settings/quota.people', { value: 10 }],
    ['GET', '/api/admin/plans'],
    ['POST', '/api/admin/plans', { slug: 'team', name: 'Team', rules: {} }],
    ['PATCH', '/api/admin/plans/team', { description: 'x' }],
    ['DELETE', '/api/admin/plans/team'],
    ['GET', '/api/admin/groups'],
    ['POST', '/api/admin/groups', { name: '新组', source: 'local' }],
    ['GET', G],
    ['PATCH', G, { description: 'x' }],
    ['GET', `${G}/members`],
    ['POST', `${G}/members`, { userIds: ['01FXDAVE01'] }],
    ['DELETE', `${G}/members/01FXDAVE01`],
    ['GET', `${G}/spaces`],
    ['POST', `${G}/members/batch`, { rows: [{ user: 'dave' }], dryRun: true }],
    ['DELETE', '/api/admin/groups/01GPONE001'],
    ['GET', '/api/admin/mail'],
    ['PUT', '/api/admin/mail', { host: 'smtp.example.test' }],
    ['POST', '/api/admin/mail/test', { to: 'a@example.test' }],
    ['GET', '/api/admin/security'],
    ['PUT', '/api/admin/security', { captcha: { siteKey: 'k' } }],
    ['GET', '/api/admin/provider-templates'],
    ['GET', '/api/admin/providers'],
    ['POST', '/api/admin/providers', { slug: 'other', kind: 'oidc', name: 'Other' }],
    ['PATCH', '/api/admin/providers/other', { name: 'Other 2' }],
    ['POST', '/api/admin/providers/company/check'],
    ['POST', '/api/admin/providers/company/test'],
    ['GET', '/api/admin/providers/company/test'],
    ['DELETE', '/api/admin/providers/other'],
    ['GET', '/api/admin/audit'],
    ['GET', '/api/admin/audit/kinds'],
    ['POST', '/api/admin/audit/purge?dry_run=true', { category: 'all' }],
    ['POST', '/api/admin/audit/purge', { category: 'reads', before: '2000-01-01' }],
    ['GET', '/api/admin/tokens'],
    ['DELETE', '/api/admin/tokens/01TK000001'],
    ['GET', '/api/admin/grants'],
    ['DELETE', '/api/admin/grants/01GR000001'],
    ['GET', '/api/admin/daily'],
    [
      'PUT',
      '/api/admin/daily/apis/quotes',
      {
        id: 'quotes',
        name: 'Quotes',
        lang: 'en',
        url: 'https://example.org/q',
        text: 'q',
        source: '',
        author: '',
        link: '',
        refresh: 'daily',
        refreshMinutes: 0,
        skipNew: true,
        rps: 1,
        enabled: true,
        headers: [],
      },
    ],
    ['POST', '/api/admin/daily/try', { api: {}, lang: 'en', date: '2026-11-20' }],
    ['PUT', '/api/admin/daily/lines', { lang: 'en', text: 'one\ttwo\nthree', format: 'lines' }],
    ['GET', '/api/admin/daily/lines?lang=en'],
    ['POST', '/api/admin/daily/lines/preview', { text: 'one', format: 'lines' }],
    ['DELETE', '/api/admin/daily/lines?lang=en'],
    ['DELETE', '/api/admin/daily/apis/quotes'],
    ['PUT', '/api/admin/daily/providers/hitokoto', { enabled: true }],
    ['DELETE', `/api/users/01FXDAVE01`],
  ]
}
