// The administration console: people, invites, spaces, storage, usage, the recycle bin, tenants, plans, settings,
// secrets, groups, mail, sign-in security, the audit log, tokens and the daily text. Each route reads or writes the
// records in data/admin.ts. None checks who asks, what a value may be, a quota or a name's form: a test that needs the
// server's refusal says it with `fx.fail`.

import type {
  DomainJoinMode,
  EmergencyPlanLine,
  JoinOffPlanLine,
  JoinRequest,
  JoinRequestList,
  AuthProvider,
  AdminSpace,
  AdminStorageBody,
  AuditItem,
  CapabilityPlanLine,
  ConfirmResult,
  AdminDailyBody,
  DailyApi,
  TenantDaily,
  Group,
  GroupPerson,
  PermissionKey,
  Job,
  PersonUsage,
  ProviderInput,
  RecycleItem,
  RestoreResult,
  SettingLower,
  SiteSetting,
  StoragePerson,
  SpaceDeletionPreview,
  Tenant,
  TenantDomain,
  TenantMail,
  StorageTarget,
  StorageTargets,
  TenantCaptcha,
  TenantSetting,
  User,
  UserDeletionPlan,
} from '../../types.ts'
import registries from '../../generated/registries.json' with { type: 'json' }
import { isLooser } from '../../strictness.ts'
import { TENANT_KEYS } from '../data/settingDefs.ts'
import { DAILY_PROVIDERS } from '../data/dailyRegistry.ts'
import {
  changeProvider,
  makeProvider,
  PROVIDER_TEMPLATES,
  AUDIT_CATEGORIES,
  DEFAULT_TENANT,
  type GroupRec,
  type OrgMemberRec,
  type PersonRec,
} from '../data/admin.ts'
import type { FixtureData, SpaceData } from '../data/model.ts'
import type { UserRec } from '../data/people.ts'
import { add, find, newId, paged, Refusal, remove, reply, rfc3339, type Ctx, type Route } from '../kit.ts'
import { forgeCheck, forgeCreate, forgeDelete, forgeGet, forgePatch, isForge, repoItems } from './connections.ts'

const now = (c: Ctx) => rfc3339(c.now())
type ProviderInputLike = ProviderInput & { slug?: string }
const A = (c: Ctx) => c.data.admin
// Every space of the server: the ones the signed-in person belongs to, and the ones they only administer.
const spacesOf = (c: Ctx) => [...c.data.spaces, ...A(c).otherSpaces]
const signedIn = (d: FixtureData) => d.auth.users.find((u) => u.id === d.auth.signedIn) ?? d.auth.users[0]
const who = (u: Pick<UserRec, 'id' | 'username' | 'name'>) => ({ id: u.id, username: u.username, name: u.name })
const has = (text: string, q: string | null) => !q || text.toLowerCase().includes(q.toLowerCase())
const page = <T>(c: Ctx, rows: T[]) => paged(rows, c.query, 50)

// --- people ---------------------------------------------------------------------------------------------------------

function person(c: Ctx, id: string): PersonRec {
  return (A(c).people[id] ??= { sessions: [], links: [], passkeys: [] })
}
function userOf(c: Ctx, id: string): UserRec {
  return find(c.data.auth.users, (u) => u.id === id || u.username === id, 'the person')
}
// The list has the counts and when the person was last active, one person's page the counts, a change neither.
function userView(c: Ctx, u: UserRec, shown: 'list' | 'one' | 'change' = 'list'): User {
  const { password: _p, passkeys, permissions: _perm, ...rest } = u
  void _p
  void _perm
  const rec = person(c, u.id)
  return {
    ...rest,
    quota: rec.quota ?? { spaces: null, bytes: null, pages: null },
    ...(shown !== 'change' ? { passkeys: passkeys ?? rec.passkeys.length, sso: rec.links.length } : {}),
    ...(shown === 'list' ? { lastActive: rec.lastActive ?? u.created } : {}),
  }
}

// --- spaces ---------------------------------------------------------------------------------------------------------

function adminSpace(c: Ctx, id: string): AdminSpace {
  const s = find(spacesOf(c), (x) => x.info.id === id, 'the space')
  const owner = who(c.data.auth.users.find((u) => u.id === c.data.auth.signedIn) ?? c.data.auth.users[0] ?? DEAD)
  const extra = A(c).spaceExtra[id] ?? {}
  return {
    id: s.info.id,
    name: s.info.name,
    personal: s.info.personal,
    inbox: s.info.inbox,
    created: now(c),
    disabled: !!s.info.disabled,
    owner,
    members: 1,
    sizeBytes: null,
    sizeAt: null,
    sync: s.info.sync ?? 'local',
    location: 'server',
    counted: true,
    view: A(c).views[id] ?? null,
    ...({ tenant: DEFAULT_TENANT } as object),
    ...extra,
    storage: {
      cache: 'local',
      pinned: false,
      exempt: false,
      lastUsed: now(c),
      cloneBytes: 0,
      indexBytes: 0,
      assetCacheBytes: 0,
      assets: 'space',
      remote: null,
      ...extra.storage,
    },
  }
}
const DEAD = { id: '', username: '', name: '' }

// A job as GET /api/admin/jobs has it: done, unless the caller says otherwise.
function jobOf(c: Ctx, init: Pick<Job, 'kind'> & Partial<Job>): Job {
  const me = signedIn(c.data)
  const at = rfc3339(c.now())
  return add(A(c).jobs, {
    id: newId(c.data, '01JB'),
    subject: '',
    state: 'done',
    total: 0,
    done: 0,
    bytesTotal: 0,
    bytesDone: 0,
    failed: [],
    error: '',
    created: at,
    updated: at,
    expires: null,
    madeBy: { id: me.id, username: me.username },
    ...init,
  })
}

function recycled(c: Ctx, init: Partial<RecycleItem>): RecycleItem {
  const me = signedIn(c.data)
  const at = c.now()
  return add(A(c).recycle, {
    id: newId(c.data, '01RC'),
    kind: 'space',
    tenant: DEFAULT_TENANT,
    space: null,
    user: null,
    with: [],
    bytes: 0,
    deletedAt: rfc3339(at),
    deletedBy: { id: me.id, username: me.username },
    purgeAt: rfc3339(at + 30 * 86_400_000),
    reason: '',
    state: 'ready',
    job: null,
    restorable: true,
    problems: null as unknown as string[],
    ...init,
  })
}

// --- settings and tenants -------------------------------------------------------------------------------------------

const siteOf = (c: Ctx, key: string): SiteSetting => find(A(c).settings, (s) => s.key === key, 'the setting')

// The rule the tenant's layer is held to: the site's rule for this tenant when it has one in effect, else the site's.
function aboveOf(def: SiteSetting, own: TenantSetting['tenant']) {
  const rule = own?.rules?.find((r) => r.inEffect)
  // A key that governs the site's own people holds no tenant by its site layer (the server's TenantDefault).
  const site = def.ownPeopleOnly
    ? { lower: { mode: 'allow' } as SettingLower, floor: 'invite' }
    : { lower: def.site.lower, floor: def.site.value }
  return { lower: rule?.lower ?? site.lower, floor: rule?.value ?? site.floor, byRule: !!rule?.lower }
}

function tenantSetting(c: Ctx, tenant: string, def: SiteSetting): TenantSetting {
  const own = A(c).tenantRules[tenant]?.[def.key] ?? null
  const above = aboveOf(def, own)
  // A tenant's value under a minimum counts only while it is not looser than it (kept, not in effect, otherwise).
  if (own && own.value != null && !own.siteLocked && above.lower.mode === 'tighten')
    own.inEffect = !isLooser(def.strictness, def.kind, def.choices, own.value, above.floor)
  return {
    key: def.key,
    kind: def.kind,
    layers: def.layers,
    ...(def.choices ? { choices: def.choices } : {}),
    ...(def.strictness ? { strictness: def.strictness } : {}),
    site: { value: def.site.value, lower: def.site.lower },
    tenant: own ?? { value: null, lower: null, inEffect: true, siteLocked: false },
    ...(above.lower.mode === 'allow'
      ? {}
      : {
          reason: {
            by: above.byRule ? ('rule' as const) : ('site' as const),
            ...above.lower,
            ...(above.lower.mode === 'tighten' ? { floor: above.floor } : {}),
          },
        }),
    // A rule that is not in effect leaves the site's value.
    effective: own && own.inEffect && own.value !== null && own.value !== undefined ? own.value : above.floor,
  }
}

// A rule as a write sends it: without a note it keeps the stored one, with one (even empty) it replaces it, and a
// rule that allows everything has none.
function ruleWritten(sent: SettingLower | null | undefined, stored: SettingLower | null | undefined): SettingLower {
  if (!sent || sent.mode === 'allow') return { mode: 'allow' }
  const note = sent.note !== undefined ? sent.note : stored?.note
  if ((note ?? '').length > 200) throw new Refusal(400, 'invalid', 'note is at most 200 characters')
  const { note: _drop, ...rest } = sent
  void _drop
  return note ? { ...rest, note } : rest
}

// What the server refuses of a tenant's value under the rule above it.
function checkTenantValue(def: SiteSetting, above: ReturnType<typeof aboveOf>, v: unknown) {
  if (v === null || v === undefined) return
  if (above.lower.mode === 'lock') throw new Refusal(409, 'setting_locked', `${def.key} is locked`)
  if (above.lower.mode === 'tighten' && isLooser(def.strictness, def.kind, def.choices, v, above.floor))
    throw new Refusal(409, 'setting_restricted', `${def.key}: at least as strict as the site's value`)
  if (above.lower.mode === 'restrict') {
    const l = above.lower
    if (l.max !== undefined && typeof v === 'number' && v > l.max)
      throw new Refusal(409, 'setting_restricted', `${def.key}: at most ${l.max}`)
    if (l.options && !l.options.includes(v as string | boolean))
      throw new Refusal(409, 'setting_restricted', `${def.key}: one of the site's options`)
  }
}

function tenantView(c: Ctx, t: Tenant): Tenant {
  if (!t.default) return t
  return { ...t, usage: { ...t.usage, people: c.data.auth.users.length, spaces: spacesOf(c).length } }
}

function secretsOf(c: Ctx, tenant?: string) {
  const rows = tenant
    ? (A(c).secrets.tenants[tenant] ??= {
        'mail.password': { name: 'mail.password', set: false },
        'captcha.secret': { name: 'captcha.secret', set: false },
      })
    : A(c).secrets.site
  return rows
}

// A tenant's own sender as the server shows it, with whose mailer its messages go by now: its own when enabled, else the
// site's while mail.useSite is in effect and the site's mail is on, else none.
function tenantMailOf(c: Ctx): TenantMail {
  const base: TenantMail = A(c).tenantMail[c.params.id] ?? {
    enabled: false,
    host: '',
    port: 587,
    security: 'starttls',
    username: '',
    hasPassword: false,
    from: '',
    fromName: '',
    replyTo: '',
    status: { ok: false, checked: null, message: '' },
    sender: '',
  }
  const useSite = A(c).tenantRules[c.params.id]?.['mail.useSite']
  const lent = (useSite?.rules?.[0]?.value ?? useSite?.value) !== false
  return { ...base, sender: base.enabled ? 'tenant' : lent && A(c).mail.enabled ? 'site' : '' }
}

// A tenant's storage target as the server shows it: the one in use (none: null) and the earlier ones with spaces on them.
function storageTargetsOf(c: Ctx): StorageTargets {
  const s = A(c).storageTarget[c.params.id]
  return s ? { target: s.target, old: [...s.old] } : { target: null, old: [] }
}

// A tenant's own captcha provider as the server shows it: in force (`ready`) when it is on and complete.
function tenantCaptchaOf(c: Ctx): TenantCaptcha {
  const base: TenantCaptcha = A(c).tenantCaptcha[c.params.id] ?? {
    enabled: false,
    provider: 'image',
    siteKey: '',
    hasSecret: false,
    ready: false,
  }
  return { ...base, ready: base.enabled && (base.provider === 'image' || (base.siteKey !== '' && base.hasSecret)) }
}

// --- a tenant's own single sign-on (3.6 d3): the same providers, owned by the tenant ---

function tenantProvidersOf(c: Ctx): AuthProvider[] {
  return A(c).providers.filter((p) => p.owner === c.params.id)
}
// A provider as the server shows it: with the tenant's verified domains routed to it.
function withRoutes(c: Ctx, p: AuthProvider): AuthProvider {
  const routed = (A(c).domains[p.owner] ?? []).filter((d) => d.provider === p.id).map((d) => d.domain)
  return { ...p, domains: routed.sort() }
}
function tenantProvider(c: Ctx): AuthProvider {
  return find(tenantProvidersOf(c), (p) => p.id === c.params.provider, 'the provider')
}
// Turned on only once the tenant has a verified domain.
function needDomain(c: Ctx, on: boolean | undefined) {
  if (on && !(A(c).domains[c.params.id] ?? []).some((d) => d.verifiedAt))
    throw new Refusal(409, 'domain_required', 'Verify a domain for this organisation first.')
}

// --- email domains ---

function domainsOf(c: Ctx, tenant: string): TenantDomain[] {
  return (A(c).domains[tenant] ??= [])
}
function domainOf(c: Ctx): TenantDomain {
  const key = decodeURIComponent(c.params.domain).toLowerCase()
  return find(domainsOf(c, c.params.id), (d) => d.domain === key || d.display === key, 'the domain')
}
// A code of the right form, the same for the same input (the fixtures have no randomness of their own).
function codeFor(seed: string): string {
  let h = 2166136261
  for (const ch of seed) h = Math.imul(h ^ ch.charCodeAt(0), 16777619) >>> 0
  const abc = 'abcdefghijklmnopqrstuvwxyz234567'
  let out = ''
  for (let i = 0; i < 26; i++) {
    h = Math.imul(h ^ i, 16777619) >>> 0
    out += abc[h % 32]
  }
  return out
}
export function newDomain(key: string, at: string, codeExpires: string): TenantDomain {
  return {
    domain: key,
    display: key,
    mixedScript: false,
    state: 'unverified',
    verifiedAt: null,
    missingSince: null,
    lapsedAt: null,
    checkedAt: null,
    nextCheckAt: null,
    codeExpires,
    codeExpired: false,
    lastCheck: null,
    nextCheckAllowedAt: null,
    restrictOrgs: false,
    provider: null,
    join: 'off',
    recordName: `_petalbook.${key}`,
    code: null,
    records: null,
    created: at,
  }
}
// An administrator approves (the account is made, a member of the tenant) or denies a request that waits.
function decideJoin(c: Ctx, approve: boolean): JoinRequest {
  const j = find(A(c).joinRequests[c.params.id] ?? [], (x) => x.id === c.params.req, 'the request')
  if (j.state !== 'pending') throw new Refusal(409, 'join_decided', 'This request is no longer waiting.')
  const me = c.data.auth.users.find((u) => u.id === c.data.auth.signedIn)
  j.state = approve ? 'approved' : 'denied'
  j.decidedAt = rfc3339(c.now())
  j.decidedBy = me ? { id: me.id, name: me.name } : null
  if (approve) j.user = newId(c.data, '01JU')
  return { ...j }
}
// As a list shows it: never the code.
const listed = (d: TenantDomain): TenantDomain => ({ ...d, code: null, records: null })
// The CNAME only when the server has a public address (A(c).siteHost), as the server's.
const withCode = (c: Ctx, d: TenantDomain, code: string): TenantDomain => ({
  ...d,
  code,
  records: {
    txt: { name: d.recordName, value: `petalbook-verify=${code}` },
    cname: A(c).siteHost ? { name: d.recordName, target: `${code}.verify.${A(c).siteHost}` } : null,
  },
})

// What deleting a person does, worked out from the spaces they own: the ones nobody else is in go to the bin with
// them, the shared ones go to the heir named (and need one when none is).
function deletionPlan(c: Ctx, u: UserRec, heir?: string): UserDeletionPlan {
  const owned = spacesOf(c)
    .map((s) => adminSpace(c, s.info.id))
    .filter((s) => s.owner?.id === u.id)
  const ref = (s: AdminSpace) => ({ id: s.id, name: s.name, personal: s.personal })
  const shared = owned.filter((s) => !s.personal && s.members > 1)
  const to = heir ? c.data.auth.users.find((x) => x.id === heir) : undefined
  return {
    user: { id: u.id, username: u.username },
    recycle: owned.filter((s) => !shared.includes(s)).map((s) => ({ space: ref(s), bytes: 0 })),
    transfer: to ? shared.map((s) => ({ space: ref(s), to: { id: to.id, username: to.username }, why: 'heir' })) : [],
    leave: [],
    revoke: { tokens: 0, grants: 0, passkeys: 0, identities: 0, github: false, sessions: 0, connections: [] },
    groups: 0,
    needsHeir: to ? [] : shared.map(ref),
    blockers: u.id === c.data.auth.signedIn ? [{ reason: 'self' }] : [],
    bytes: 0,
    recycleDays: 30,
  }
}

function spacePreview(c: Ctx, s: SpaceData): SpaceDeletionPreview {
  return {
    space: { id: s.info.id, name: s.info.name },
    pages: s.pages.length,
    bytes: 0,
    heldBytes: 0,
    attachments: { inSpace: null, repository: false },
    members: adminSpace(c, s.info.id).members,
    groups: 0,
    drafts: 0,
    remote: { url: '', kept: false },
    assetsRemote: { url: '', kept: false },
    cache: 'local',
    exportable: true,
    recycleDays: 30,
  }
}

// --- a confirmed action ---------------------------------------------------------------------------------------------

// The features whose use is counted: switching one off while a tenant uses it needs change_capabilities'
// confirmation first (features.domains: its claims; features.ownSso: its own sign-in providers, 3.6 d3).
const COUNTED = ['features.domains', 'features.ownSso', 'features.ownCaptcha']

// Switching a counted feature off while tenants use it needs change_capabilities' confirmation first.
function capabilityRefusal(c: Ctx, tenant?: string) {
  const b = c.body as { value?: unknown; siteRule?: { value?: unknown } | null; confirm?: string }
  if (!COUNTED.includes(c.params.key) || b.confirm) return
  if (b.value !== false && b.siteRule?.value !== false) return
  refuseOff(c, capabilityLines(c, tenant, c.params.key))
}
// A plan whose rule has a counted feature off, given to (or changed for) tenants that use it.
function planRefusal(c: Ctx, rules: Record<string, unknown> | undefined, tenants: string[]) {
  if ((c.body as { confirm?: string }).confirm) return
  for (const key of COUNTED) {
    const r = rules?.[key] as { value?: unknown } | null | undefined
    if (r?.value !== false) continue
    refuseOff(
      c,
      capabilityLines(c, undefined, key).filter((l) => tenants.includes(l.tenant)),
    )
  }
}
function refuseOff(_c: Ctx, lines: CapabilityPlanLine[]) {
  if (lines.length) throw new Refusal(409, 'confirm_required', 'The feature is in use', { plan: lines })
}
function capabilityLines(c: Ctx, tenant?: string, key = 'features.domains'): CapabilityPlanLine[] {
  if (key === 'features.ownCaptcha') {
    return Object.entries(A(c).tenantCaptcha)
      .filter(([id, v]) => v.enabled && (!tenant || id === tenant))
      .map(([id, v]) => {
        const t = A(c).tenants.find((x) => x.id === id)
        return { tenant: id, slug: t?.slug ?? id, name: t?.name ?? id, feature: key, captcha: v.provider }
      })
  }
  if (key === 'features.ownSso') {
    const by = new Map<string, AuthProvider[]>()
    for (const p of A(c).providers)
      if (p.owner !== 'site' && (!tenant || p.owner === tenant)) by.set(p.owner, [...(by.get(p.owner) ?? []), p])
    return [...by].map(([id, list]) => {
      const t = A(c).tenants.find((x) => x.id === id)
      return {
        tenant: id,
        slug: t?.slug ?? id,
        name: t?.name ?? id,
        feature: key,
        providers: list.length,
        enabled: list.filter((p) => p.enabled).length,
      }
    })
  }
  return Object.entries(A(c).domains)
    .filter(([id, list]) => list.length > 0 && (!tenant || id === tenant))
    .map(([id, list]) => {
      const t = A(c).tenants.find((x) => x.id === id)
      return {
        tenant: id,
        slug: t?.slug ?? id,
        name: t?.name ?? id,
        feature: 'features.domains',
        domains: list.length,
        verified: list.filter((d) => d.verifiedAt).length,
        requests: waitingJoins(c, id).length,
      }
    })
}

// The requests to join a tenant that wait (by one of its domains, or any).
function waitingJoins(c: Ctx, tenant: string, domain?: string): JoinRequest[] {
  return (A(c).joinRequests[tenant] ?? []).filter((j) => j.state === 'pending' && (!domain || j.domain === domain))
}
// Turning a domain's join off, or removing it, while requests wait needs domain_join_off's confirmation first; with
// it, they are cancelled.
function joinOff(c: Ctx, domain: string, confirm: string | undefined) {
  const waiting = waitingJoins(c, c.params.id, domain)
  if (waiting.length === 0) return
  if (!confirm) {
    const line: JoinOffPlanLine = { tenant: c.params.id, domain, requests: waiting.length }
    throw new Refusal(409, 'confirm_required', 'People are waiting to join by this domain', { plan: [line] })
  }
  for (const j of waiting) {
    j.state = 'cancelled'
    j.decidedAt = rfc3339(c.now())
  }
}

// What set_emergency would do to the membership, and what would refuse it.
function emergencyPlan(c: Ctx, m: OrgMemberRec, on: boolean) {
  const u = find(c.data.auth.users, (x) => x.id === m.userId, 'the person')
  const tenant = c.params.tenant ?? ''
  const others = membersOf(c, tenant).filter((x) => x.emergency && x.userId !== m.userId).length
  const count = others + (m.emergency ? 1 : 0)
  const ready = m.role === 'admin' && m.state === 'active' && !!u.passkeys
  const ssoOnly = A(c).tenantRules[tenant]?.['signin.ssoOnly']?.value === true
  const blockers: { reason: 'emergency_not_ready' | 'emergency_limit' | 'last_emergency_account' }[] = []
  if (on && !m.emergency && !ready) blockers.push({ reason: 'emergency_not_ready' })
  else if (on && !m.emergency && count >= 2) blockers.push({ reason: 'emergency_limit' })
  else if (!on && m.emergency && ssoOnly && others === 0) blockers.push({ reason: 'last_emergency_account' })
  const line: EmergencyPlanLine = {
    tenant,
    user: u.id,
    username: u.username,
    name: u.name,
    emergency: on,
    current: m.emergency,
    ready,
    count,
    ssoOnly,
  }
  return { plan: [line], blockers }
}

function confirmPlan(c: Ctx): ConfirmResult {
  const b = c.body as { action: string; spaces?: string[]; users?: string[]; items?: string[]; heir?: string }
  const token = `c_${newId(c.data, '')}`
  if (b.action === 'set_emergency') {
    const body = c.body as { tenant?: string; users?: string[]; emergency?: boolean }
    c.params.tenant = body.tenant ?? ''
    const m = find(membersOf(c, c.params.tenant), (x) => x.userId === body.users?.[0], 'the member')
    const p = emergencyPlan(c, m, body.emergency === true)
    A(c).confirms[token] = { action: 'set_emergency', spaces: [], users: body.users ?? [], items: [] }
    return {
      confirm: token,
      expires: rfc3339(c.now() + 600_000),
      count: 3,
      plan: p.plan as unknown as ConfirmResult['plan'],
      bytes: 0,
      needsHeir: [],
      blockers: p.blockers,
    }
  }
  if (b.action === 'domain_join_off') {
    const { tenant = '', domain = '' } = c.body as { tenant?: string; domain?: string }
    const line: JoinOffPlanLine = { tenant, domain, requests: waitingJoins(c, tenant, domain).length }
    return {
      confirm: token,
      expires: rfc3339(c.now() + 600_000),
      count: 2,
      plan: [line] as unknown as ConfirmResult['plan'],
      bytes: 0,
      needsHeir: [],
      blockers: [],
    }
  }
  if (b.action === 'change_capabilities') {
    const plan = capabilityLines(c, (c.body as { tenant?: string }).tenant, (c.body as { key?: string }).key)
    return {
      confirm: token,
      expires: rfc3339(c.now() + 600_000),
      count: 2,
      plan: plan as unknown as ConfirmResult['plan'],
      bytes: 0,
      needsHeir: [],
      blockers: [],
    }
  }
  A(c).confirms[token] = { action: b.action, spaces: b.spaces ?? [], users: b.users ?? [], items: b.items ?? [] }
  const spaces = (b.spaces ?? []).map((id) => {
    const s = spacesOf(c).find((x) => x.info.id === id)
    if (s && b.action === 'delete_spaces') return spacePreview(c, s)
    return { space: { id, name: s?.info.name ?? id }, action: b.action }
  })
  const needsHeir: ConfirmResult['needsHeir'] = []
  const blockers: ConfirmResult['blockers'] = []
  const users = (b.users ?? []).map((id) => {
    const u = c.data.auth.users.find((x) => x.id === id)
    if (u && b.action === 'delete_users') {
      const p = deletionPlan(c, u, b.heir)
      if (p.needsHeir.length) needsHeir.push({ user: id, spaces: p.needsHeir })
      for (const k of p.blockers) blockers.push({ user: id, reason: k.reason })
      return p
    }
    return { user: { id, username: u?.username ?? id }, action: b.action }
  })
  const items = (b.items ?? []).map((id) => {
    const r = A(c).recycle.find((x) => x.id === id)
    return {
      item: id,
      kind: r?.kind ?? 'space',
      name: r?.space?.name ?? r?.user?.username ?? id,
      bytes: 0,
      action: b.action,
      deletedAt: r?.deletedAt ?? now(c),
    }
  })
  const plan = [...spaces, ...users, ...items] as ConfirmResult['plan']
  return {
    confirm: token,
    expires: rfc3339(c.now() + 300_000),
    count: plan.length,
    plan,
    bytes: 0,
    needsHeir,
    blockers,
  }
}

// What a confirmed action does to the things it named: the job is done at once, and the records show the result.
function applyBulk(c: Ctx, plan: { action: string; spaces: string[]; users: string[]; items: string[] }) {
  for (const id of plan.spaces) {
    const s = spacesOf(c).find((x) => x.info.id === id)
    if (!s) continue
    const extra = A(c).spaceExtra[id] ?? {}
    const storage = (patch: object) =>
      (A(c).spaceExtra[id] = { ...extra, storage: { ...adminSpace(c, id).storage, ...patch } })
    if (plan.action === 'disable_spaces') s.info.disabled = true
    else if (plan.action === 'enable_spaces') s.info.disabled = false
    else if (plan.action === 'pin') storage({ pinned: true })
    else if (plan.action === 'unpin') storage({ pinned: false })
    else if (plan.action === 'evict') storage({ cache: 'evicted' })
    else if (plan.action === 'delete_spaces') {
      for (const list of [c.data.spaces, A(c).otherSpaces]) if (list.includes(s)) remove(list, s)
      recycled(c, { kind: 'space', space: { id, name: s.info.name, personal: s.info.personal } })
    }
  }
  for (const id of plan.users) {
    const u = c.data.auth.users.find((x) => x.id === id)
    if (!u) continue
    if (plan.action === 'disable_users') u.disabled = true
    else if (plan.action === 'enable_users') u.disabled = false
    else if (plan.action === 'delete_users') {
      remove(c.data.auth.users, u)
      recycled(c, { kind: 'user', user: { id, username: u.username } })
    }
  }
  if (plan.action === 'restore' || plan.action === 'purge')
    A(c).recycle = A(c).recycle.filter((r) => !plan.items.includes(r.id))
}

// An organization's memberships as the members list shows them: the name and address of the account and nothing else.
// The console's warning: the tenant requires single sign-on and no emergency account of it is ready.
function emergencyWarning(c: Ctx, tenant: string): boolean {
  if (A(c).tenantRules[tenant]?.['signin.ssoOnly']?.value !== true) return false
  return !membersOf(c, tenant).some((m) => m.emergency && memberView(c, m).ready)
}

function memberView(c: Ctx, m: OrgMemberRec) {
  const u = find(c.data.auth.users, (x) => x.id === m.userId, 'the person')
  return {
    userId: u.id,
    username: u.username,
    name: u.name,
    email: u.email,
    role: m.role,
    via: m.via,
    state: m.state,
    emergency: m.emergency,
    // An active administrator with a password and a passkey.
    ready: m.role === 'admin' && m.state === 'active' && !!u.passkeys,
    joined: m.joined,
    disabled: u.disabled,
    you: u.id === c.data.auth.signedIn,
  }
}
const membersOf = (c: Ctx, tenant: string): OrgMemberRec[] => (A(c).members[tenant] ??= [])
const memberOf = (c: Ctx): OrgMemberRec =>
  find(membersOf(c, c.params.tenant), (m) => m.userId === c.params.id, 'the member')

export const adminRoutes: Route[] = [
  // --- an organization's members: role, suspension and removal; never the account ---
  [
    'GET',
    '/api/admin/tenants/:tenant/members',
    (c) => {
      const q = c.query
      const rows = membersOf(c, c.params.tenant)
        .map((m) => memberView(c, m))
        .filter((m) => has(`${m.username} ${m.name}`, q.get('q')))
        .filter((m) => !q.get('role') || m.role === q.get('role'))
        .filter((m) => !q.get('state') || m.state === q.get('state'))
      rows.sort((a, b) => a.name.localeCompare(b.name))
      const p = page(c, rows)
      return { members: p.items, next: p.next, emergencyWarning: emergencyWarning(c, c.params.tenant) }
    },
  ],
  [
    'PATCH',
    '/api/admin/tenants/:tenant/members/:id',
    (c) => {
      const m = memberOf(c)
      const b = c.body as { role?: OrgMemberRec['role']; state?: OrgMemberRec['state'] }
      if (b.role) m.role = b.role
      if (b.state) m.state = b.state
      return { member: memberView(c, m) }
    },
  ],
  [
    'PUT',
    '/api/admin/tenants/:tenant/members/:id/emergency',
    (c) => {
      const m = memberOf(c)
      const b = c.body as { emergency?: boolean; confirm?: string }
      if (typeof b.emergency !== 'boolean') throw new Refusal(400, 'invalid', 'Send emergency as true or false.')
      const plan = emergencyPlan(c, m, b.emergency)
      if (!b.confirm)
        throw new Refusal(
          409,
          'confirm_required',
          'Designating an emergency account changes how the organization is entered',
          {
            plan: plan.plan,
          },
        )
      if (!A(c).confirms[b.confirm]) throw new Refusal(404, 'not_found', 'No such confirmation.')
      delete A(c).confirms[b.confirm]
      const refusal = plan.blockers[0]
      if (refusal) throw new Refusal(409, refusal.reason, refusal.reason)
      m.emergency = b.emergency
      return { member: memberView(c, m) }
    },
  ],
  [
    'DELETE',
    '/api/admin/tenants/:tenant/members/:id',
    (c) => {
      remove(membersOf(c, c.params.tenant), memberOf(c))
    },
  ],
  // --- people ---
  [
    'GET',
    '/api/users',
    (c) => {
      const q = c.query
      const rows = c.data.auth.users
        .filter((u) => has(`${u.username} ${u.name}`, q.get('q')))
        .filter((u) => !q.get('role') || (q.get('role') === 'site' ? u.siteAdmin : u.role === q.get('role')))
        .filter((u) => !q.get('state') || (q.get('state') === 'disabled') === u.disabled)
        .filter((u) => !q.get('enabled') || !u.disabled)
        .map((u) => userView(c, u))
      // The order the list was asked in (the oldest first when it was not).
      const by = c.query.get('sort') === 'name' ? 'name' : 'created'
      const sign = c.query.get('order') === 'desc' ? -1 : 1
      rows.sort((a, b) => sign * String(a[by]).localeCompare(String(b[by])))
      const p = page(c, rows)
      return { users: p.items, next: p.next }
    },
  ],
  [
    'GET',
    '/api/users/:id',
    (c) => {
      const u = userOf(c, c.params.id)
      const v = userView(c, u, 'one')
      return {
        user: {
          ...v,
          emails: u.email ? [{ email: u.email, primary: true, verified: u.emailVerified, created: u.created }] : [],
        },
      }
    },
  ],
  [
    'PATCH',
    '/api/users/:id',
    (c) => {
      const u = userOf(c, c.params.id)
      const { quota, emailMode: _mode, ...rest } = c.body
      void _mode
      Object.assign(u, rest)
      if (quota) person(c, u.id).quota = { spaces: null, bytes: null, pages: null, ...person(c, u.id).quota, ...quota }
      return { user: userView(c, u, 'change') }
    },
  ],
  [
    'DELETE',
    '/api/users/:id',
    (c) => {
      const u = userOf(c, c.params.id)
      remove(c.data.auth.users, u)
      return recycled(c, { kind: 'user', user: { id: u.id, username: u.username } })
    },
  ],
  [
    'GET',
    '/api/users/:id/memberships',
    (c) => ({
      // The spaces a person owns (the console's records know no other membership).
      spaces: spacesOf(c)
        .filter((s) => adminSpace(c, s.info.id).owner?.id === userOf(c, c.params.id).id)
        .map((s) => ({ id: s.info.id, name: s.info.name, role: 'owner', personal: s.info.personal })),
      groups: A(c)
        .groups.filter((g) => g.members.includes(c.params.id))
        .map((g) => ({ id: g.id, name: g.name, source: g.source })),
    }),
  ],
  ['GET', '/api/users/:id/sessions', (c) => ({ sessions: person(c, c.params.id).sessions })],
  [
    'DELETE',
    '/api/users/:id/sessions',
    (c) => {
      const p = person(c, c.params.id)
      const ended = p.sessions.length
      p.sessions = []
      return { ended }
    },
  ],
  [
    'DELETE',
    '/api/users/:id/sessions/:session',
    (c) => {
      const p = person(c, c.params.id)
      p.sessions = p.sessions.filter((s) => s.id !== c.params.session)
    },
  ],
  ['GET', '/api/users/:id/links', (c) => ({ links: person(c, c.params.id).links })],
  [
    'DELETE',
    '/api/users/:id/links/:link',
    (c) => {
      const p = person(c, c.params.id)
      p.links = p.links.filter((l) => l.id !== c.params.link)
    },
  ],
  ['GET', '/api/users/:id/passkeys', (c) => ({ passkeys: person(c, c.params.id).passkeys })],
  [
    'DELETE',
    '/api/users/:id/passkeys/:passkey',
    (c) => {
      const p = person(c, c.params.id)
      p.passkeys = p.passkeys.filter((k) => k.id !== c.params.passkey)
    },
  ],
  ['POST', '/api/users/:id/password', () => undefined],
  [
    'POST',
    '/api/users/:id/password-reset',
    (c) => {
      const u = userOf(c, c.params.id)
      c.data.sent.mail.push({ to: u.email, kind: 'reset' })
      return { sent: true }
    },
  ],
  [
    // An account made by hand: no password, a one-time link that sets it (mailed too when mail is on and there is an
    // address). Not gated by the registration mode.
    'POST',
    '/api/admin/users',
    (c) => {
      const { username, name, email = '', role = 'member' } = c.body
      if (!username) throw new Refusal(400, 'invalid', 'A username is needed.')
      if (c.data.auth.users.some((u) => u.username === username))
        throw new Refusal(409, 'exists', 'That username is taken.')
      if (email && c.data.auth.users.some((u) => u.email === email))
        throw new Refusal(409, 'email_taken', 'That address belongs to an account.')
      const acting = /^tenant:(.+)$/.exec(c.fx.requests.at(-1)?.scope ?? '')?.[1]
      const tenant = A(c).tenants.find((t) => t.id === (c.body.tenant ?? acting ?? DEFAULT_TENANT))
      if (!tenant) throw new Refusal(404, 'not_found', 'No such tenant.')
      if (role === 'admin' && tenant.default && signedIn(c.data).siteAdmin && c.body.siteAdmin === undefined)
        throw new Refusal(400, 'site_admin_explicit', 'Say whether this makes a site administrator.')
      const me = signedIn(c.data)
      const rec: UserRec = {
        ...me,
        id: newId(c.data, '01FU'),
        username,
        name: name || username,
        email,
        emailVerified: false,
        role,
        siteAdmin: role === 'admin' && tenant.default && c.body.siteAdmin === true,
        passkeys: undefined,
        password: '',
        tenant: { id: tenant.id, name: tenant.name, slug: tenant.slug },
        created: now(c),
        permissions: undefined,
      }
      add(c.data.auth.users, rec)
      const { password: _p, passkeys: _k, permissions: _perm, ...made } = rec
      void _p
      void _k
      void _perm
      const mailed = c.data.auth.forgot && email !== ''
      const token = `welcome-${rec.id}`
      if (mailed) c.data.sent.mail.push({ to: email, kind: 'welcome', token: `${token}-mail` })
      return reply(201, {
        user: made,
        signIn: 'link',
        link: `https://notes.example.test/reset-password#${token}`,
        expires: rfc3339(c.now() + 7 * 86_400_000),
        mail: mailed ? 'sent' : 'none',
      })
    },
  ],
  ['GET', '/api/invites', (c) => ({ invites: A(c).invites })],
  [
    'POST',
    '/api/invites',
    (c) => {
      const me = signedIn(c.data)
      const inv = add(A(c).invites, {
        id: newId(c.data, '01IV'),
        role: c.body.role ?? 'member',
        created: now(c),
        expires: rfc3339(c.now() + (c.body.days ?? 7) * 86_400_000),
        createdBy: me.username,
        tenant: DEFAULT_TENANT,
      })
      const { createdBy: _by, ...made } = inv
      void _by
      return reply(201, { ...made, token: `invite-${inv.id}`, siteAdmin: false })
    },
  ],
  [
    'DELETE',
    '/api/invites/:id',
    (c) =>
      remove(
        A(c).invites,
        find(A(c).invites, (i) => i.id === c.params.id),
      ),
  ],
  [
    'GET',
    '/api/admin/users/:id/deletion',
    (c) => deletionPlan(c, userOf(c, c.params.id), c.query.get('heir') ?? undefined),
  ],
  [
    'POST',
    '/api/admin/users/:id/view-as',
    (c) => {
      const id = `va_${newId(c.data, '')}`
      A(c).views[`as:${c.params.id}`] = { since: now(c), until: rfc3339(c.now() + 3_600_000) }
      return { id, until: rfc3339(c.now() + 3_600_000) }
    },
  ],
  ['DELETE', '/api/admin/users/:id/view-as', (c) => void delete A(c).views[`as:${c.params.id}`]],

  // --- spaces ---
  [
    'GET',
    '/api/admin/spaces',
    (c) => {
      const q = c.query
      const rows = spacesOf(c)
        .map((s) => adminSpace(c, s.info.id))
        .filter((s) => has(s.name, q.get('q')))
        .filter((s) => !q.get('cache') || s.storage.cache === q.get('cache'))
        .filter((s) => !q.get('owner') || s.owner?.id === q.get('owner'))
        .filter((s) => !q.get('overdue') || s.storage.remote?.overdue)
        .filter((s) => !q.get('pinned') || s.storage.pinned)
        .filter((s) => !q.get('exempt') || s.storage.exempt)
      return page(c, rows)
    },
  ],
  ['GET', '/api/admin/spaces/:id', (c) => adminSpace(c, c.params.id)],
  [
    'PUT',
    '/api/admin/spaces/:id/storage',
    (c) => {
      const cur = adminSpace(c, c.params.id)
      const storage = { ...cur.storage }
      if ('pin' in c.body) storage.pinned = !!c.body.pin
      if ('exempt' in c.body) storage.exempt = !!c.body.exempt
      A(c).spaceExtra[c.params.id] = { ...A(c).spaceExtra[c.params.id], storage }
      return adminSpace(c, c.params.id)
    },
  ],
  [
    'POST',
    '/api/admin/spaces/:id/evict',
    (c) => {
      const cur = adminSpace(c, c.params.id)
      A(c).spaceExtra[c.params.id] = { ...A(c).spaceExtra[c.params.id], storage: { ...cur.storage, cache: 'evicted' } }
    },
  ],
  [
    'POST',
    '/api/admin/spaces/:id/size',
    (c) => {
      // What measuring finds is what a test put in the space's record (nothing: an empty directory).
      const had = A(c).spaceExtra[c.params.id]
      const out = { sizeBytes: had?.sizeBytes ?? 0, sizeAt: had?.sizeAt ?? now(c) }
      A(c).spaceExtra[c.params.id] = { ...had, ...out }
      return out
    },
  ],
  [
    'POST',
    '/api/admin/spaces/:id/transfer',
    (c) => {
      const u = userOf(c, c.body.userId)
      A(c).spaceExtra[c.params.id] = { ...A(c).spaceExtra[c.params.id], owner: who(u) }
    },
  ],
  [
    'POST',
    '/api/admin/spaces/:id/takeover',
    (c) => {
      A(c).spaceExtra[c.params.id] = { ...A(c).spaceExtra[c.params.id], owner: who(signedIn(c.data)) }
    },
  ],
  [
    'POST',
    '/api/admin/spaces/:id/disable',
    (c) => void (find(spacesOf(c), (s) => s.info.id === c.params.id).info.disabled = true),
  ],
  [
    'POST',
    '/api/admin/spaces/:id/enable',
    (c) => void (find(spacesOf(c), (s) => s.info.id === c.params.id).info.disabled = false),
  ],
  [
    'DELETE',
    '/api/admin/spaces/:id',
    (c) => {
      const s = find(spacesOf(c), (x) => x.info.id === c.params.id, 'the space')
      for (const list of [c.data.spaces, A(c).otherSpaces]) if (list.includes(s)) remove(list, s)
      return recycled(c, {
        kind: 'space',
        space: { id: s.info.id, name: s.info.name, personal: s.info.personal },
        reason: c.body.reason ?? '',
      })
    },
  ],
  [
    'GET',
    '/api/admin/spaces/:id/deletion',
    (c) =>
      spacePreview(
        c,
        find(spacesOf(c), (x) => x.info.id === c.params.id, 'the space'),
      ),
  ],
  [
    'POST',
    '/api/admin/spaces/:id/view',
    (c) => {
      const v = { since: now(c), until: rfc3339(c.now() + 3_600_000) }
      A(c).views[c.params.id] = v
      return { space: c.params.id, until: v.until }
    },
  ],
  ['DELETE', '/api/admin/spaces/:id/view', (c) => void delete A(c).views[c.params.id]],
  [
    'GET',
    '/api/admin/status',
    (c) => ({
      version: 'fixture',
      startedAt: now(c),
      uptimeSeconds: 0,
      database: 'sqlite',
      spaces: spacesOf(c).length,
      users: c.data.auth.users.length,
      openSpaces: spacesOf(c).length,
      diskFreeBytes: 50 * 1024 ** 3,
      goVersion: 'go1.27.4',
      build: { commit: '3f9c2ab', time: '2026-11-25T22:48:00Z', timeKind: 'commit', modified: false },
      storage: {
        spaces: { local: spacesOf(c).length, full: 0, partial: 0, evicted: 0, restoring: 0 },
        cloneBytes: 0,
        indexBytes: 0,
        assetCacheBytes: 0,
        clonesBudget: null,
        assetsBudget: 5 * 1024 ** 3,
        restoresWaiting: 0,
        remotes: { inGrace: 0, overdue: 0 },
      },
    }),
  ],
  ['GET', '/api/admin/permissions', () => ({ permissions: [] })],
  // Where the signed-in person may act: the site for a site administrator, else their own tenant, and every tenant
  // they hold a role in besides (scopeTenants), by name.
  [
    'GET',
    '/api/admin/scopes',
    (c) => {
      const me = signedIn(c.data)
      const mine = me.permissions ?? []
      const site = mine.includes('site.tenants.manage')
      const own = mine.includes('tenant.settings.read')
      // The keys a tenant's own role gives: every tenant key (the fixture has no narrower role).
      const tenantKeys = registries.permissions.filter((p) => p.scope === 'tenant').map((p) => p.name as PermissionKey)
      const ids = new Set([...(!site && own ? [me.tenant?.id ?? DEFAULT_TENANT] : []), ...A(c).scopeTenants])
      const tenants = A(c)
        .tenants.filter((t) => ids.has(t.id))
        .sort((a, b) => a.name.toLowerCase().localeCompare(b.name.toLowerCase()) || a.id.localeCompare(b.id))
        .map((t) => ({
          kind: 'tenant' as const,
          id: t.id,
          name: t.name,
          capacity: 'tenant_admin' as const,
          permissions: A(c).scopeKeys[t.id] ?? tenantKeys,
        }))
      const scopes = [
        ...(site ? [{ kind: 'site' as const, capacity: 'site_admin' as const, permissions: mine }] : []),
        ...tenants,
      ]
      if (scopes.length === 0) throw new Refusal(403, 'forbidden', 'Only an administrator may do that.')
      return { scopes }
    },
  ],

  // --- storage and usage ---
  [
    'GET',
    '/api/admin/storage',
    (c): AdminStorageBody => ({
      remotes: { since: null },
      git: { version: '2.53.0', partialClone: true },
      affected: { inGrace: 0, overdue: 0, exempt: 0 },
      summary: {
        tenant: null,
        spaces: { local: spacesOf(c).length, full: 0, partial: 0, evicted: 0, archived: 0, restoring: 0 },
        people: c.data.auth.users.length,
        dormant: 0,
        heldBytes: 0,
        usageBytes: 0,
        assetCacheBytes: 0,
        recycle: { items: A(c).recycle.length, bytes: 0 },
        exports: { items: A(c).exports.length, bytes: 0 },
        remotes: { inGrace: 0, overdue: 0 },
        recycleDays: 30,
        diskFreeBytes: 50 * 1024 ** 3,
        measuredAt: now(c),
      },
    }),
  ],
  [
    'GET',
    '/api/admin/storage/people',
    (c) => {
      const rows = c.data.auth.users
        .filter((u) => has(`${u.username} ${u.name}`, c.query.get('q')))
        .map((u): StoragePerson => storagePerson(c, u))
      return page(c, rows)
    },
  ],
  [
    'GET',
    '/api/admin/storage/people/:id',
    (c) => {
      const u = userOf(c, c.params.id)
      return {
        ...storagePerson(c, u),
        items: spacesOf(c)
          .map((s) => adminSpace(c, s.info.id))
          .filter((s) => s.owner?.id === u.id),
      }
    },
  ],
  [
    'GET',
    '/api/admin/usage',
    (c) => {
      const num = (key: string) => (siteOf(c, key).site.value as number | null) ?? null
      const rows = c.data.auth.users
        .map((u): PersonUsage => {
          const rec = person(c, u.id)
          const own = rec.quota ?? { spaces: null, bytes: null, pages: null }
          return {
            user: who(u),
            tenant: u.tenant?.id ?? DEFAULT_TENANT,
            spaces: spacesOf(c).length,
            bytes: 0,
            pages: 0,
            limits: {
              spaces: own.spaces ?? num('quota.spacesPerPerson'),
              bytes: own.bytes ?? num('quota.bytesPerPerson'),
              pages: own.pages ?? num('quota.pagesPerPerson'),
            },
            own,
            ownInEffect: { spaces: true, bytes: true, pages: true },
            over: [],
            near: [],
            measuredAt: null,
            ...rec.usage,
          }
        })
        .filter((r) => !c.query.get('over') || r.over.length > 0)
        .filter((r) => !c.query.get('near') || r.over.length > 0 || r.near.length > 0)
        .sort((a, b) => b.bytes - a.bytes)
      return page(c, rows)
    },
  ],

  // --- the recycle bin, confirmed actions, jobs, exports ---
  [
    'GET',
    '/api/admin/recycle',
    (c) =>
      page(
        c,
        A(c).recycle.filter((r) => !c.query.get('kind') || r.kind === c.query.get('kind')),
      ),
  ],
  [
    'POST',
    '/api/admin/recycle/:id/restore',
    (c): RestoreResult => {
      const item = find(A(c).recycle, (r) => r.id === c.params.id, 'the item')
      remove(A(c).recycle, item)
      return {
        restored: { item: item.id, ...(item.space ? { space: { id: item.space.id, name: item.space.name } } : {}) },
        skipped: [],
      }
    },
  ],
  [
    'DELETE',
    '/api/admin/recycle/:id',
    (c) => {
      const item = find(A(c).recycle, (r) => r.id === c.params.id, 'the item')
      remove(A(c).recycle, item)
      return reply(202, { ...item, state: 'purging', job: newId(c.data, '01JB') })
    },
  ],
  ['POST', '/api/admin/confirm', (c) => confirmPlan(c)],
  [
    'POST',
    '/api/admin/bulk',
    (c) => {
      const plan = find(Object.entries(A(c).confirms), ([k]) => k === c.body.confirm, 'the confirmation')[1]
      const total = plan.spaces.length + plan.users.length + plan.items.length
      applyBulk(c, plan)
      const job = jobOf(c, { kind: 'bulk', action: plan.action as never, total, done: total })
      return reply(202, { job })
    },
  ],
  [
    'GET',
    '/api/admin/jobs',
    (c) =>
      page(
        c,
        [...A(c).jobs]
          .reverse()
          .filter((j) => !c.query.get('kind') || j.kind === c.query.get('kind'))
          .filter((j) => !c.query.get('state') || j.state === c.query.get('state')),
      ),
  ],
  ['GET', '/api/admin/jobs/:id', (c) => ({ job: find(A(c).jobs, (j) => j.id === c.params.id, 'the job') })],
  ['GET', '/api/admin/exports', (c) => page(c, A(c).exports)],
  [
    'POST',
    '/api/admin/exports',
    (c) => {
      const me = signedIn(c.data)
      const id = newId(c.data, '01EX')
      const ex = add(A(c).exports, {
        id,
        tenant: DEFAULT_TENANT,
        madeBy: { id: me.id, username: me.username },
        spaces: [
          ...((c.body.spaces ?? []) as string[]).map((id) => ({
            space: id,
            name: spacesOf(c).find((s) => s.info.id === id)?.info.name ?? id,
            spaceId: id,
            open: true,
          })),
          ...((c.body.items ?? []) as string[]).map((id) => ({ item: id, name: id, spaceId: id, open: false })),
        ],
        history: !!c.body.history,
        state: 'ready' as const,
        warnings: [],
        bytes: 0,
        created: now(c),
        expires: rfc3339(c.now() + 7 * 86_400_000),
        total: 0,
        done: 0,
        bytesDone: 0,
      })
      ex.total = ex.done = ex.spaces.length
      const job = jobOf(c, { id, kind: 'export', total: ex.total, done: ex.done, expires: ex.expires })
      return reply(202, { job })
    },
  ],
  [
    'DELETE',
    '/api/admin/exports/:id',
    (c) => {
      const ex = find(A(c).exports, (e) => e.id === c.params.id, 'the export')
      const job = A(c).jobs.find((j) => j.id === ex.id)
      if (job) remove(A(c).jobs, job)
      return remove(A(c).exports, ex)
    },
  ],

  // --- tenants, plans, settings, secrets ---
  [
    'GET',
    '/api/admin/tenants',
    (c) => {
      const rows = A(c)
        .tenants.filter((t) => has(`${t.name} ${t.slug}`, c.query.get('q')))
        .filter((t) => !c.query.get('origin') || t.origin === c.query.get('origin'))
        .map((t) => tenantView(c, t))
      return { ...page(c, rows), count: A(c).tenants.length }
    },
  ],
  [
    'POST',
    '/api/admin/tenants',
    (c) => {
      const at = now(c)
      const { admin, ...rest } = c.body
      const t = add(A(c).tenants, {
        id: newId(c.data, '01TN'),
        slug: rest.slug,
        name: rest.name,
        default: false,
        disabled: false,
        registration: { mode: 'invite' },
        quota: { people: null, spaces: null, bytes: null, pages: null },
        plan: null,
        origin: 'admin' as const,
        createdBy: '',
        usage: { people: 0, spaces: 0, bytes: 0, pages: 0, measuredAt: null, over: [] },
        created: at,
        updated: at,
      })
      // A first administrator named: the invite they accept (the token is shown once).
      if (admin) {
        const inv = {
          id: newId(c.data, '01IV'),
          token: `invite-${t.id}`,
          role: 'admin' as const,
          created: at,
          expires: rfc3339(c.now() + 7 * 86_400_000),
          username: admin.username,
          you: false,
        }
        return reply(201, { ...t, invite: inv })
      }
      return reply(201, t)
    },
  ],
  [
    'GET',
    '/api/admin/tenants/:id',
    (c) => ({
      ...tenantView(
        c,
        find(A(c).tenants, (t) => t.id === c.params.id, 'the tenant'),
      ),
      emergencyWarning: emergencyWarning(c, c.params.id),
    }),
  ],
  [
    'GET',
    '/api/admin/tenants/:id/overview',
    (c) => {
      const t = tenantView(
        c,
        find(A(c).tenants, (x) => x.id === c.params.id, 'the tenant'),
      )
      const admins = c.data.auth.users.filter((u) => u.role === 'admin' && (u.tenant?.id ?? DEFAULT_TENANT) === t.id)
      return {
        tenant: t,
        createdByName: '',
        groups: A(c).groups.length,
        admins: admins.map((u) => ({ ...who(u), siteAdmin: !!u.siteAdmin, disabled: u.disabled })),
        adminCount: admins.length,
        recentAdminActivity: [],
        featuresOff: Object.entries(c.data.features)
          .filter(([, on]) => !on)
          .map(([k]) => k),
      }
    },
  ],
  [
    'PATCH',
    '/api/admin/tenants/:id',
    (c) =>
      Object.assign(
        find(A(c).tenants, (t) => t.id === c.params.id, 'the tenant'),
        c.body,
        { updated: now(c) },
      ),
  ],
  [
    'DELETE',
    '/api/admin/tenants/:id',
    (c) =>
      remove(
        A(c).tenants,
        find(A(c).tenants, (t) => t.id === c.params.id, 'the tenant'),
      ),
  ],
  [
    'PUT',
    '/api/admin/tenants/:id/plan',
    (c) => {
      const t = find(A(c).tenants, (x) => x.id === c.params.id, 'the tenant')
      const plan = c.body.plan ? find(A(c).plans, (p) => p.slug === c.body.plan, 'the plan') : null
      planRefusal(c, plan?.rules as Record<string, unknown> | undefined, [t.id])
      t.plan = plan ? { slug: plan.slug, name: plan.name } : null
      return { plan: t.plan, cleared: [], ssoOnlyUncovered: { tenants: [], count: 0 } }
    },
  ],
  [
    'GET',
    '/api/admin/tenants/:id/settings',
    (c) => ({
      settings: A(c)
        .settings.filter((s) => TENANT_KEYS.includes(s.key))
        .map((s) => tenantSetting(c, c.params.id, s)),
    }),
  ],
  [
    'PUT',
    '/api/admin/tenants/:id/settings/:key',
    (c) => {
      capabilityRefusal(c, c.params.id)
      const def = siteOf(c, c.params.key)
      const rules = (A(c).tenantRules[c.params.id] ??= {})
      const own = (rules[def.key] ??= { value: null, lower: null, inEffect: true, siteLocked: false })
      const b = c.body
      if ('value' in b) {
        if (!('siteLock' in b) && !('siteRule' in b)) checkTenantValue(def, aboveOf(def, own), b.value)
        own.value = b.value
      }
      if ('lower' in b) own.lower = b.lower ? ruleWritten(b.lower, own.lower) : null
      if ('siteLock' in b) {
        own.siteLocked = !!b.siteLock
        // The site's lock is a manual rule that forces the value.
        if (own.siteLocked)
          own.rules = [
            {
              source: 'manual',
              value: own.value,
              lower: { mode: 'lock' },
              inEffect: true,
              setBy: signedIn(c.data).username,
            },
          ]
        else delete own.rules
      }
      if ('siteRule' in b) {
        if (b.siteRule === null) {
          own.value = null
          delete own.rules
        } else {
          own.value = b.siteRule.value ?? null
          own.rules = [
            {
              source: 'manual',
              value: b.siteRule.value,
              inEffect: true,
              setBy: signedIn(c.data).username,
              ...b.siteRule,
              lower: b.siteRule.lower
                ? ruleWritten(
                    b.siteRule.lower,
                    own.rules?.find((r: { source: string }) => r.source === 'manual')?.lower,
                  )
                : null,
            },
          ]
        }
      }
      return tenantSetting(c, c.params.id, def)
    },
  ],
  // --- a tenant's email domains: a claim shows its records once; "Check now" finds the record when the test or the
  // demo marked the domain published (`published`), and waits a minute after each check ---
  [
    'GET',
    '/api/admin/tenants/:id/domains',
    (c) => ({ domains: domainsOf(c, c.params.id).map(listed), siteHost: A(c).siteHost }),
  ],
  [
    'POST',
    '/api/admin/tenants/:id/domains',
    (c) => {
      const b = c.body as { domain?: string }
      const key = (b.domain ?? '').trim().toLowerCase().replace(/\.$/, '')
      if (!/^[a-z0-9-]+(\.[a-z0-9-]+)+$/.test(key)) throw new Refusal(400, 'invalid', 'Not a domain')
      const list = domainsOf(c, c.params.id)
      if (list.some((d) => d.domain === key)) throw new Refusal(409, 'domain_exists', 'Claimed already')
      const at = c.now()
      const d = newDomain(key, rfc3339(at), rfc3339(at + 7 * 86_400_000))
      list.push(d)
      list.sort((a, b) => (a.domain < b.domain ? -1 : 1))
      return reply(201, withCode(c, d, codeFor(key)))
    },
  ],
  [
    'POST',
    '/api/admin/tenants/:id/domains/:domain/verify',
    (c) => {
      const d = domainOf(c)
      const at = rfc3339(c.now())
      if (d.nextCheckAllowedAt && d.nextCheckAllowedAt > at)
        throw new Refusal(429, 'rate_limited', 'Checked a moment ago')
      if (d.state !== 'verified' && d.state !== 'missing' && d.codeExpired)
        throw new Refusal(409, 'domain_code_expired', 'The code expired')
      const found = A(c).publishedDomains.includes(d.domain)
      d.lastCheck = {
        at,
        by: 'manual',
        result: found ? 'found' : 'missing',
        via: found ? 'txt' : '',
        seen: [],
        error: '',
      }
      d.checkedAt = at
      d.nextCheckAllowedAt = rfc3339(c.now() + 60_000)
      if (found) {
        d.missingSince = null
        if (d.state !== 'verified') {
          d.state = 'verified'
          d.verifiedAt = at
          d.lapsedAt = null
          d.nextCheckAt = rfc3339(c.now() + 86_400_000)
        }
      }
      return listed(d)
    },
  ],
  [
    'POST',
    '/api/admin/tenants/:id/domains/:domain/code',
    (c) => {
      const d = domainOf(c)
      if (d.state === 'verified' || d.state === 'missing') throw new Refusal(409, 'domain_verified', 'Verified')
      d.codeExpires = rfc3339(c.now() + 7 * 86_400_000)
      d.codeExpired = false
      return withCode(c, d, codeFor(d.domain + d.codeExpires))
    },
  ],
  [
    'PATCH',
    '/api/admin/tenants/:id/domains/:domain',
    (c) => {
      const d = domainOf(c)
      const b = c.body as { restrictOrgs?: boolean; provider?: string | null; join?: DomainJoinMode; confirm?: string }
      if (b.join !== undefined) {
        if (!['off', 'auto', 'request'].includes(b.join))
          throw new Refusal(400, 'invalid', 'Join is off, auto or request.')
        if (b.join !== 'off' && !d.verifiedAt)
          throw new Refusal(409, 'domain_required', 'Verify the domain first: people join by a verified domain only.')
        if (b.join === 'off') joinOff(c, d.domain, b.confirm)
        d.join = b.join
      }
      if (b.restrictOrgs !== undefined) d.restrictOrgs = b.restrictOrgs === true
      if (b.provider !== undefined) {
        if (b.provider !== null) find(tenantProvidersOf(c), (p) => p.id === b.provider, 'the provider')
        if (b.provider !== null && !d.verifiedAt)
          throw new Refusal(409, 'domain_required', 'Verify the domain first: only a verified domain is routed.')
        d.provider = b.provider
      }
      return listed(d)
    },
  ],
  [
    'DELETE',
    '/api/admin/tenants/:id/domains/:domain',
    (c) => {
      const d = domainOf(c)
      joinOff(c, d.domain, c.query.get('confirm') ?? undefined)
      remove(domainsOf(c, c.params.id), d)
      return reply(204)
    },
  ],
  // --- a tenant's requests to join by domain (3.6 d5) ---
  [
    'GET',
    '/api/admin/tenants/:id/join-requests',
    (c) => {
      const all = c.query.get('state') === 'all'
      const items = (A(c).joinRequests[c.params.id] ?? []).filter((j) => all || j.state === 'pending')
      return { items: items.map((j) => ({ ...j })), next: null } satisfies JoinRequestList
    },
  ],
  ['POST', '/api/admin/tenants/:id/join-requests/:req/approve', (c) => decideJoin(c, true)],
  ['POST', '/api/admin/tenants/:id/join-requests/:req/deny', (c) => decideJoin(c, false)],
  [
    'GET',
    '/api/admin/domains',
    (c) => {
      const rows = Object.entries(A(c).domains).flatMap(([id, list]) => {
        const t = A(c).tenants.find((x) => x.id === id)
        return list.map((d) => ({ ...listed(d), tenant: { id, slug: t?.slug ?? '', name: t?.name ?? '' } }))
      })
      const shown = c.query.get('verified') === 'true' ? rows.filter((d) => d.verifiedAt) : rows
      return { domains: shown.sort((a, b) => (a.domain < b.domain ? -1 : 1)), next: null }
    },
  ],
  [
    'POST',
    '/api/admin/domains/:domain/assign',
    (c) => {
      const to = (c.body as { tenant?: string }).tenant ?? ''
      const from = Object.keys(A(c).domains).find((id) =>
        A(c).domains[id].some((d) => d.domain === c.params.domain && d.verifiedAt),
      )
      if (!from) throw new Refusal(404, 'not_found', 'No organization has verified that domain')
      const d = find(A(c).domains[from], (x) => x.domain === c.params.domain, 'the domain')
      remove(A(c).domains[from], d)
      const list = domainsOf(c, to)
      const had = list.find((x) => x.domain === d.domain)
      if (had) remove(list, had)
      list.push(d)
      const t = A(c).tenants.find((x) => x.id === to)
      return { ...listed(d), tenant: { id: to, slug: t?.slug ?? '', name: t?.name ?? '' } }
    },
  ],
  ['GET', '/api/admin/tenants/:id/secrets', (c) => ({ secrets: Object.values(secretsOf(c, c.params.id)) })],
  [
    'PUT',
    '/api/admin/tenants/:id/secrets/:name',
    (c) => {
      secretsOf(c, c.params.id)[c.params.name] = { name: c.params.name, set: true, updatedAt: now(c) }
      return { secrets: Object.values(secretsOf(c, c.params.id)) }
    },
  ],
  [
    'DELETE',
    '/api/admin/tenants/:id/secrets/:name',
    (c) => {
      secretsOf(c, c.params.id)[c.params.name] = { name: c.params.name, set: false }
      return { secrets: Object.values(secretsOf(c, c.params.id)) }
    },
  ],
  ['GET', '/api/admin/secrets', (c) => ({ secrets: Object.values(secretsOf(c)) })],
  [
    'PUT',
    '/api/admin/secrets/:name',
    (c) => {
      secretsOf(c)[c.params.name] = { name: c.params.name, set: true, updatedAt: now(c) }
      return { secrets: Object.values(secretsOf(c)) }
    },
  ],
  [
    'DELETE',
    '/api/admin/secrets/:name',
    (c) => {
      secretsOf(c)[c.params.name] = { name: c.params.name, set: false }
      return { secrets: Object.values(secretsOf(c)) }
    },
  ],
  ['GET', '/api/admin/settings', (c) => ({ settings: A(c).settings })],
  [
    'PUT',
    '/api/admin/settings/:key',
    (c) => {
      capabilityRefusal(c)
      const s = siteOf(c, c.params.key)
      if ('value' in c.body) s.site.value = c.body.value
      if ('lower' in c.body) {
        if (s.ownPeopleOnly && c.body.lower && c.body.lower.mode !== 'allow')
          throw new Refusal(400, 'invalid', `${s.key} governs the site's own people only: set a rule for the tenant`)
        if (c.body.lower?.mode === 'tighten' && !s.strictness)
          throw new Refusal(400, 'invalid', `${s.key} has no order of strictness, so it cannot be tightened`)
        s.site.lower = ruleWritten(c.body.lower, s.site.lower)
      }
      // A feature's switch is what GET /api/settings tells the pages.
      if (typeof s.site.value === 'boolean' && s.key in c.data.features) c.data.features[s.key] = s.site.value
      return s
    },
  ],
  [
    'GET',
    '/api/admin/plans',
    (c) => ({
      plans: A(c).plans.map((p) => ({ ...p, tenants: A(c).tenants.filter((t) => t.plan?.slug === p.slug).length })),
    }),
  ],
  [
    'POST',
    '/api/admin/plans',
    (c) => {
      const { slug, name, description = '', rules = {} } = c.body
      return reply(201, add(A(c).plans, { slug, name, description, rules, tenants: 0 }))
    },
  ],
  [
    'PATCH',
    '/api/admin/plans/:slug',
    (c) => {
      const p = find(A(c).plans, (x) => x.slug === c.params.slug, 'the plan')
      const { rules, ...rest } = c.body
      delete rest.confirm
      planRefusal(
        c,
        rules,
        A(c)
          .tenants.filter((t) => t.plan?.slug === p.slug)
          .map((t) => t.id),
      )
      Object.assign(p, rest)
      for (const [k, v] of Object.entries((rules ?? {}) as Record<string, unknown>)) {
        if (v === null) delete p.rules[k]
        else p.rules[k] = v as never
      }
      return {
        ...p,
        affected: A(c)
          .tenants.filter((t) => t.plan?.slug === p.slug)
          .map((t) => t.id),
        ssoOnlyUncovered: { tenants: [], count: 0 },
      }
    },
  ],
  [
    'DELETE',
    '/api/admin/plans/:slug',
    (c) =>
      remove(
        A(c).plans,
        find(A(c).plans, (x) => x.slug === c.params.slug, 'the plan'),
      ),
  ],

  // --- groups ---
  [
    'GET',
    '/api/admin/groups',
    (c) => {
      const rows = A(c)
        .groups.filter((g) => has(g.name, c.query.get('q')))
        .filter((g) => !c.query.get('source') || g.source === c.query.get('source'))
        .filter((g) => !c.query.get('user') || g.members.includes(c.query.get('user')!))
        .map(groupView)
      return page(c, rows)
    },
  ],
  [
    'POST',
    '/api/admin/groups',
    (c) => {
      const at = now(c)
      const g = add(A(c).groups, {
        id: newId(c.data, '01GP'),
        name: c.body.name,
        description: c.body.description ?? '',
        source: c.body.source ?? 'local',
        people: 0,
        spaces: 0,
        mappedFrom: [],
        created: at,
        updated: at,
        members: [],
        spaceRefs: [],
      })
      return reply(201, groupView(g))
    },
  ],
  ['GET', '/api/admin/groups/:id', (c) => groupView(find(A(c).groups, (g) => g.id === c.params.id, 'the group'))],
  [
    'PATCH',
    '/api/admin/groups/:id',
    (c) =>
      groupView(
        Object.assign(
          find(A(c).groups, (g) => g.id === c.params.id, 'the group'),
          c.body,
          { updated: now(c) },
        ),
      ),
  ],
  [
    'DELETE',
    '/api/admin/groups/:id',
    (c) =>
      remove(
        A(c).groups,
        find(A(c).groups, (g) => g.id === c.params.id, 'the group'),
      ),
  ],
  [
    'GET',
    '/api/admin/groups/:id/members',
    (c) => {
      const g = find(A(c).groups, (x) => x.id === c.params.id, 'the group')
      const rows = g.members
        .map((id) => c.data.auth.users.find((u) => u.id === id))
        .filter((u): u is UserRec => !!u && has(`${u.username} ${u.name}`, c.query.get('q')))
        .map((u): GroupPerson => ({
          userId: u.id,
          username: u.username,
          name: u.name,
          disabled: u.disabled,
          from: [],
          added: g.created,
        }))
      return page(c, rows)
    },
  ],
  [
    'POST',
    '/api/admin/groups/:id/members',
    (c) => {
      const g = find(A(c).groups, (x) => x.id === c.params.id, 'the group')
      const ids = c.body.userIds as string[]
      const fresh = ids.filter((id) => !g.members.includes(id))
      g.members.push(...fresh)
      return { added: fresh.length, already: ids.length - fresh.length }
    },
  ],
  [
    'POST',
    '/api/admin/groups/:id/members/batch',
    (c) => {
      const g = find(A(c).groups, (x) => x.id === c.params.id, 'the group')
      const summary: Record<string, number> = {}
      const results = (c.body.rows as { user: string }[]).map((r, i) => {
        const u = c.data.auth.users.find((x) => x.id === r.user || x.username === r.user)
        const status = !u ? 'not_found' : g.members.includes(u.id) ? 'already_member' : 'ok'
        if (u && status === 'ok' && !c.body.dryRun) g.members.push(u.id)
        summary[status] = (summary[status] ?? 0) + 1
        return { row: i + 1, user: r.user, status, ...(u ? { userId: u.id, username: u.username, name: u.name } : {}) }
      })
      return { dryRun: !!c.body.dryRun, results, summary }
    },
  ],
  [
    'DELETE',
    '/api/admin/groups/:id/members/:user',
    (c) => {
      const g = find(A(c).groups, (x) => x.id === c.params.id, 'the group')
      g.members = g.members.filter((id) => id !== c.params.user)
    },
  ],
  [
    'GET',
    '/api/admin/groups/:id/spaces',
    (c) => page(c, find(A(c).groups, (x) => x.id === c.params.id, 'the group').spaceRefs),
  ],

  // --- mail ---
  ['GET', '/api/admin/mail', (c) => A(c).mail],
  [
    'PUT',
    '/api/admin/mail',
    (c) => {
      const { password, ...rest } = c.body
      Object.assign(A(c).mail, rest)
      if (password !== undefined) A(c).mail.hasPassword = password !== ''
      return A(c).mail
    },
  ],
  [
    'POST',
    '/api/admin/mail/test',
    (c) => {
      c.data.sent.mail.push({ to: c.body.to, kind: 'test' })
      return { ok: true }
    },
  ],

  // --- a tenant's own sender (3.6) ---
  ['GET', '/api/admin/tenants/:id/mail', (c) => tenantMailOf(c)],
  [
    'PUT',
    '/api/admin/tenants/:id/mail',
    (c) => {
      const { password, ...rest } = c.body
      const next = { ...tenantMailOf(c), ...rest }
      if (next.security === 'none')
        throw new Refusal(400, 'mail_insecure', 'Security none is not allowed for an organisation.')
      if (/^(localhost|127\.|10\.|192\.168\.|169\.254\.)/.test(next.host))
        throw new Refusal(400, 'mail_host_not_public', 'The mail server must be at a public address.')
      if (next.enabled && !next.from)
        throw new Refusal(400, 'mail_from_required', 'Give the address mail is sent from.')
      A(c).tenantMail[c.params.id] = next
      if (password !== undefined) {
        next.hasPassword = password !== ''
        secretsOf(c, c.params.id)['mail.password'] = { name: 'mail.password', set: password !== '' }
      }
      return tenantMailOf(c)
    },
  ],
  [
    'DELETE',
    '/api/admin/tenants/:id/mail',
    (c) => {
      delete A(c).tenantMail[c.params.id]
      secretsOf(c, c.params.id)['mail.password'] = { name: 'mail.password', set: false }
    },
  ],
  [
    'POST',
    '/api/admin/tenants/:id/mail/test',
    (c) => {
      if (!tenantMailOf(c).host) throw new Refusal(409, 'mail_not_configured', 'Set up the mail server first.')
      c.data.sent.mail.push({ to: c.body.to, kind: 'test' })
      return { ok: true }
    },
  ],

  // --- a tenant's own captcha provider (3.6) ---
  ['GET', '/api/admin/tenants/:id/captcha', (c) => tenantCaptchaOf(c)],
  [
    'PUT',
    '/api/admin/tenants/:id/captcha',
    (c) => {
      const { secret, ...rest } = c.body
      const cur = tenantCaptchaOf(c)
      const next: TenantCaptcha = { ...cur, ...rest }
      let hasSecret = cur.hasSecret
      if (rest.provider !== undefined && rest.provider !== cur.provider) {
        next.siteKey = rest.siteKey ?? ''
        hasSecret = false
      }
      if (secret !== undefined) hasSecret = secret !== ''
      if (next.provider === 'image' && (next.siteKey || secret))
        throw new Refusal(400, 'invalid', 'The built-in image has no keys.')
      if (next.enabled && next.provider !== 'image') {
        if (!next.siteKey) throw new Refusal(400, 'captcha_site_key_required', 'Give the site key.')
        if (!hasSecret) throw new Refusal(400, 'captcha_secret_required', 'Give the secret.')
      }
      A(c).tenantCaptcha[c.params.id] = { ...next, hasSecret }
      secretsOf(c, c.params.id)['captcha.secret'] = { name: 'captcha.secret', set: hasSecret }
      return tenantCaptchaOf(c)
    },
  ],
  [
    'DELETE',
    '/api/admin/tenants/:id/captcha',
    (c) => {
      delete A(c).tenantCaptcha[c.params.id]
      secretsOf(c, c.params.id)['captcha.secret'] = { name: 'captcha.secret', set: false }
    },
  ],
  [
    'POST',
    '/api/admin/tenants/:id/captcha/test',
    (c) => {
      const v = tenantCaptchaOf(c)
      if (v.provider === 'image') throw new Refusal(400, 'invalid', 'The built-in image needs no test.')
      if (!v.siteKey || !v.hasSecret)
        throw new Refusal(409, 'captcha_not_configured', 'Set the site key and the secret first.')
      return c.body.token === 'good'
        ? { ok: true }
        : { ok: false, message: 'the provider did not accept the token or the secret' }
    },
  ],

  // --- a tenant's storage target (3.6): the GitHub organisation its spaces' repositories are made in ---
  ['GET', '/api/admin/tenants/:id/storage/target', (c) => storageTargetsOf(c)],
  [
    'PUT',
    '/api/admin/tenants/:id/storage/target',
    (c) => {
      const inst = c.data.area.connections.installations.find(
        (i) => i.id === c.body.installation && i.owner.kind === 'organization' && i.accountType === 'Organization',
      )
      if (!inst)
        throw new Refusal(400, 'invalid', 'That installation is not one of this organization’s.', {
          reason: 'installation_not_yours',
        })
      const cur = storageTargetsOf(c)
      const prefix = String(c.body.prefix ?? '')
      const at = now(c)
      let target: StorageTarget
      if (cur.target && cur.target.installation === inst.id) {
        target = { ...cur.target, prefix, state: 'ok', reason: '', checkedAt: at, updated: at }
      } else {
        if (cur.target && cur.target.spaces > 0) cur.old.unshift({ ...cur.target, inUse: false })
        target = {
          id: newId(c.data),
          kind: 'github',
          app: 'site',
          installation: inst.id,
          owner: inst.account,
          accountId: String(inst.id * 10),
          prefix,
          state: 'ok',
          reason: '',
          checkedAt: at,
          spaces: 0,
          inUse: true,
          updatedBy: c.data.auth.users[0]?.id ?? '',
          updated: at,
          leftovers: [],
        }
      }
      A(c).storageTarget[c.params.id] = { target, old: cur.old }
      return storageTargetsOf(c)
    },
  ],
  [
    'DELETE',
    '/api/admin/tenants/:id/storage/target',
    (c) => {
      const cur = storageTargetsOf(c)
      if (!cur.target) throw new Refusal(404, 'not_found', 'This organization has no storage target.')
      if (cur.target.spaces > 0)
        throw new Refusal(409, 'conflict', 'Spaces are made at this target.', { spaces: cur.target.spaces })
      A(c).storageTarget[c.params.id] = { target: null, old: cur.old }
    },
  ],
  [
    'POST',
    '/api/admin/tenants/:id/storage/target/check',
    (c) => {
      const cur = storageTargetsOf(c)
      if (!cur.target) throw new Refusal(404, 'not_found', 'This organization has no storage target.')
      cur.target = { ...cur.target, checkedAt: now(c) }
      A(c).storageTarget[c.params.id] = cur
      return cur
    },
  ],

  // --- a tenant's own daily text interfaces (3.6) ---
  ['GET', '/api/admin/tenants/:id/daily', (c) => tenantDailyBody(c)],
  [
    'PUT',
    '/api/admin/tenants/:id/daily/apis/:api',
    (c) => {
      const s = tenantDailyState(c)
      const at = s.apis.findIndex((a) => a.id === c.params.api)
      if (at < 0 && s.apis.length >= 20) throw new Refusal(400, 'invalid', 'At most 20 interfaces.')
      const api = {
        langMap: {},
        ...c.body,
        headers: ((c.body.headers ?? []) as { name: string }[]).map((h) => ({ name: h.name, set: true })),
      }
      if (at >= 0) s.apis[at] = api
      else s.apis.push(api)
      return tenantDailyBody(c)
    },
  ],
  [
    'DELETE',
    '/api/admin/tenants/:id/daily/apis/:api',
    (c) => {
      const s = tenantDailyState(c)
      s.apis = s.apis.filter((a) => a.id !== c.params.api)
      return tenantDailyBody(c)
    },
  ],
  [
    'PUT',
    '/api/admin/tenants/:id/daily/providers/:api',
    (c) => {
      const p = find(tenantDailyState(c).providers, (x) => x.id === c.params.api, 'the provider')
      Object.assign(p, c.body)
      return tenantDailyBody(c)
    },
  ],
  ['POST', '/api/admin/tenants/:id/daily/try', (c) => ({ ok: true, message: '', url: c.body.api?.url ?? '' })],

  // --- sign-in security and providers ---
  ['GET', '/api/admin/security', (c) => securityBody(c)],
  [
    'PUT',
    '/api/admin/security',
    (c) => {
      const cap = c.body.captcha ?? {}
      if ('siteKey' in cap) A(c).captcha.siteKey = cap.siteKey
      if ('secret' in cap) A(c).captcha.hasSecret = cap.secret !== ''
      return securityBody(c)
    },
  ],
  // The one list of providers: those people sign in with, and the hosts that only hold repositories.
  [
    'GET',
    '/api/admin/providers',
    (c) => ({
      providers: [...A(c).providers.map((p) => ({ ...p, signin: true, repos: false })), ...repoItems(c)],
      linkCallback: 'https://notes.example.test/api/account/links/{id}/callback',
    }),
  ],
  ['GET', '/api/admin/provider-templates', () => ({ templates: structuredClone(PROVIDER_TEMPLATES) })],
  [
    'POST',
    '/api/admin/providers',
    (c) => {
      if (c.body.kind === 'gitlab' || c.body.kind === 'gitea' || c.body.type !== undefined) return forgeCreate(c)
      const p = makeProvider(c.body, now(c), A(c).providers.length + 1)
      // Slugs are the server's, whoever owns the provider.
      if (A(c).providers.some((x) => x.slug === p.slug)) throw new Refusal(409, 'exists', 'That slug is taken.')
      return reply(201, add(A(c).providers, p))
    },
  ],
  [
    'GET',
    '/api/admin/providers/:id',
    (c) => (isForge(c, c.params.id) ? forgeGet(c) : find(A(c).providers, (p) => p.id === c.params.id, 'the provider')),
  ],
  [
    'PATCH',
    '/api/admin/providers/:id',
    (c) =>
      isForge(c, c.params.id)
        ? forgePatch(c)
        : changeProvider(
            find(A(c).providers, (p) => p.id === c.params.id, 'the provider'),
            c.body,
            now(c),
          ),
  ],
  [
    'DELETE',
    '/api/admin/providers/:id',
    (c) =>
      isForge(c, c.params.id)
        ? forgeDelete(c)
        : remove(
            A(c).providers,
            find(A(c).providers, (p) => p.id === c.params.id, 'the provider'),
          ),
  ],
  [
    'POST',
    '/api/admin/providers/:id/check',
    (c) => {
      if (isForge(c, c.params.id)) return forgeCheck(c)
      const p = find(A(c).providers, (x) => x.id === c.params.id, 'the provider')
      p.status = { ok: true, checked: now(c), message: '' }
      return p
    },
  ],
  [
    'POST',
    '/api/admin/providers/:id/test',
    (c) => {
      const p = find(A(c).providers, (x) => x.id === c.params.id, 'the provider')
      A(c).providerTests[p.id] = {
        subject: `${p.slug}|subject-1`,
        email: 'tester@example.test',
        emailTrusted: true,
        name: 'Test Person',
        username: 'tester',
        unresolved: p.kind === 'oauth2' ? ['data.user.avatar'] : [],
        at: now(c),
      }
      return { url: `/admin/security/providers?provider_test=${p.id}` }
    },
  ],
  [
    'GET',
    '/api/admin/providers/:id/test',
    (c) => {
      const result = A(c).providerTests[c.params.id] ?? null
      delete A(c).providerTests[c.params.id]
      return { result }
    },
  ],

  // --- a tenant's own single sign-on ---
  [
    'GET',
    '/api/admin/tenants/:id/providers',
    (c) => ({
      providers: tenantProvidersOf(c).map((p) => withRoutes(c, p)),
      // The site's SSO offered to the tenant (to all, or by its list): a domain may be routed to it too (3.6 d4).
      offered: A(c)
        .providers.filter(
          (p) =>
            p.owner === 'site' &&
            p.class === 'sso' &&
            (p.tenants === 'all' || p.tenants === null || p.tenants.includes(c.params.id)),
        )
        .map((p) => ({ id: p.id, slug: p.slug, kind: p.kind, name: p.name, icon: p.icon, enabled: p.enabled })),
    }),
  ],
  [
    'POST',
    '/api/admin/tenants/:id/providers',
    (c) => {
      const b = c.body as ProviderInputLike
      if (b.template !== undefined || (b.kind !== 'oidc' && b.kind !== 'saml'))
        throw new Refusal(400, 'invalid', "An organisation's single sign-on is OpenID Connect or SAML.")
      // Its slug starts with its tenant's and a hyphen (acme-okta).
      const t = A(c).tenants.find((x) => x.id === c.params.id)
      if (t && !(b.slug ?? '').startsWith(`${t.slug}-`))
        throw new Refusal(400, 'invalid', "An organisation's provider slug starts with its own slug and a hyphen.")
      needDomain(c, b.enabled)
      if (A(c).providers.some((x) => x.slug === b.slug)) throw new Refusal(409, 'exists', 'That slug is taken.')
      const p = makeProvider(
        { ...b, owner: c.params.id, class: 'sso', enabled: b.enabled === true },
        now(c),
        A(c).providers.length + 1,
        newId(c.data, '01SS'),
      )
      return reply(201, withRoutes(c, add(A(c).providers, p)))
    },
  ],
  ['GET', '/api/admin/tenants/:id/providers/:provider', (c) => withRoutes(c, tenantProvider(c))],
  [
    'PATCH',
    '/api/admin/tenants/:id/providers/:provider',
    (c) => {
      const p = tenantProvider(c)
      const b = c.body as ProviderInputLike
      if (b.enabled && !p.enabled) needDomain(c, true)
      return withRoutes(c, changeProvider(p, b, now(c)))
    },
  ],
  [
    'DELETE',
    '/api/admin/tenants/:id/providers/:provider',
    (c) => {
      const p = tenantProvider(c)
      for (const d of A(c).domains[c.params.id] ?? []) if (d.provider === p.id) d.provider = null
      return remove(A(c).providers, p)
    },
  ],
  [
    'POST',
    '/api/admin/tenants/:id/providers/:provider/check',
    (c) => {
      const p = tenantProvider(c)
      p.status = { ok: true, checked: now(c), message: '' }
      return withRoutes(c, p)
    },
  ],
  [
    'POST',
    '/api/admin/tenants/:id/providers/:provider/test',
    (c) => {
      const p = tenantProvider(c)
      A(c).providerTests[p.id] = {
        subject: `${p.slug}|subject-1`,
        email: 'tester@example.test',
        emailTrusted: true,
        name: 'Test Person',
        username: 'tester',
        unresolved: p.kind === 'oauth2' ? ['data.user.avatar'] : [],
        at: now(c),
      }
      const back = (c.body as { return?: string } | undefined)?.return ?? '/admin/settings/signin'
      return { url: `${back}?provider_test=${p.id}` }
    },
  ],
  [
    'GET',
    '/api/admin/tenants/:id/providers/:provider/test',
    (c) => {
      tenantProvider(c)
      const result = A(c).providerTests[c.params.provider] ?? null
      delete A(c).providerTests[c.params.provider]
      return { result }
    },
  ],

  // --- the audit log ---
  [
    'GET',
    '/api/admin/audit',
    (c) => {
      const cats = (c.query.get('category') ?? '').split(',').filter(Boolean)
      const rows = A(c)
        .audit.filter((a: AuditItem) => !cats.length || cats.includes(a.category))
        .filter((a) => !c.query.get('kind') || a.kind === c.query.get('kind'))
        .filter((a) => !c.query.get('user') || a.user === c.query.get('user'))
      return page(c, rows)
    },
  ],
  ['GET', '/api/admin/audit/kinds', () => ({ categories: AUDIT_CATEGORIES })],
  // A purge by hand (site administrators): the same rules as the server's, the record of purges never deleted. A real
  // one is a job (202), done at once, with its one `audit_purged` row.
  [
    'POST',
    '/api/admin/audit/purge',
    (c) => {
      const category = typeof c.body.category === 'string' && c.body.category !== '' ? c.body.category : 'all'
      if (category !== 'all' && !AUDIT_CATEGORIES.some((k) => k.id === category))
        throw new Refusal(400, 'invalid', `Unknown category ${category}.`)
      const before = typeof c.body.before === 'string' ? c.body.before : ''
      const cutoff = before === '' ? Infinity : Date.parse(before)
      if (Number.isNaN(cutoff)) throw new Refusal(400, 'invalid', 'Before is a time (RFC 3339) or a day (YYYY-MM-DD).')
      const dry = c.query.get('dry_run') === 'true'
      const covers = (a: AuditItem) =>
        a.kind !== 'audit_purged' && (category === 'all' || a.category === category) && Date.parse(a.at) < cutoff
      const matched = A(c).audit.filter(covers).length
      const count = Math.min(matched, 1_000_000)
      if (dry) return { dryRun: true, count, more: matched > count, category, before: now(c) }
      A(c).audit = A(c).audit.filter((a) => !covers(a))
      A(c).audit.unshift({
        id: newId(c.data, '01AU'),
        at: now(c),
        kind: 'audit_purged',
        category: 'system',
        capacity: 'site_admin',
        actor: c.data.auth.signedIn,
        user: null,
        username: '',
        ip: '',
        detail: { category, before: now(c), deleted: count },
      })
      // The purge is a job, done at once here.
      return reply(202, { job: jobOf(c, { kind: 'audit.purge', done: count }) })
    },
  ],

  // --- machine access ---
  ['GET', '/api/admin/tokens', (c) => page(c, A(c).tokens)],
  [
    'DELETE',
    '/api/admin/tokens/:id',
    (c) => {
      const t = find(A(c).tokens, (x) => x.id === c.params.id, 'the token')
      t.state = 'revoked'
      t.revoked = now(c)
    },
  ],
  ['GET', '/api/admin/grants', (c) => page(c, A(c).grants)],
  [
    'DELETE',
    '/api/admin/grants/:id',
    (c) =>
      remove(
        A(c).grants,
        find(A(c).grants, (g) => g.id === c.params.id, 'the grant'),
      ),
  ],

  // --- the daily text of the server ---
  ['GET', '/api/admin/daily', (c) => dailyBody(c)],
  [
    'PUT',
    '/api/admin/daily/apis/:id',
    (c) => {
      const d = A(c).daily
      const at = d.apis.findIndex((a) => a.id === c.params.id)
      const api = {
        langMap: {},
        ...c.body,
        headers: ((c.body.headers ?? []) as { name: string }[]).map((h) => ({ name: h.name, set: true })),
      }
      if (at >= 0) d.apis[at] = api
      else d.apis.push(api)
      return dailyBody(c)
    },
  ],
  [
    'DELETE',
    '/api/admin/daily/apis/:id',
    (c) => {
      const d = A(c).daily
      d.apis = d.apis.filter((a) => a.id !== c.params.id)
      return dailyBody(c)
    },
  ],
  ['GET', '/api/admin/daily/lines', (c) => ({ lines: A(c).dailyLines[c.query.get('lang') ?? ''] ?? [] })],
  [
    'PUT',
    '/api/admin/daily/lines',
    (c) => {
      const d = A(c).daily
      const given = c.body.lines as { text: string; author?: string; source?: string }[] | undefined
      const lines = given
        ? given.map((l) => ({ text: l.text, author: l.author ?? '', source: l.source ?? '' }))
        : linesOf(c.body.text ?? '')
      A(c).dailyLines[c.body.lang] = lines
      d.lines = countLines(A(c).dailyLines, d.lines.max)
      return dailyBody(c)
    },
  ],
  ['POST', '/api/admin/daily/lines/preview', (c) => ({ lines: linesOf(c.body.text ?? '') })],
  [
    'DELETE',
    '/api/admin/daily/lines',
    (c) => {
      const d = A(c).daily
      delete A(c).dailyLines[c.query.get('lang') ?? '']
      d.lines = countLines(A(c).dailyLines, d.lines.max)
      return dailyBody(c)
    },
  ],
  ['POST', '/api/admin/daily/try', (c) => ({ ok: true, message: '', url: c.body.api?.url ?? '' })],
  [
    'PUT',
    '/api/admin/daily/providers/:id',
    (c) => {
      const p = find(A(c).daily.providers, (x) => x.id === c.params.id, 'the provider')
      Object.assign(p, c.body)
      return dailyBody(c)
    },
  ],
]

// A line of text, with who said it after a tab; blank lines are not lines.
const linesOf = (text: string): { text: string; author: string; source: string }[] =>
  text
    .split('\n')
    .filter((l) => l.trim() !== '')
    .map((l) => {
      const [t, author] = l.split('\t')
      return { text: t, author: author ?? '', source: '' }
    })
const countLines = (byLang: Record<string, unknown[]>, max: number) => ({
  total: Object.values(byLang).reduce((n, l) => n + l.length, 0),
  byLang: Object.fromEntries(Object.entries(byLang).map(([k, v]) => [k, v.length])),
  max,
})

// What the sign-in page tells the console: the mode that works now (a single-sign-on mode with no provider to sign in
// through falls back to the password), who must have a passkey, and the keys of the captcha.
function securityBody(c: Ctx) {
  const mode = siteOf(c, 'signin.mode').site.value as string
  const providers = A(c).providers.filter((p) => p.enabled).length
  const required = c.data.auth.users.filter((u) => u.passkeyRequired)
  return {
    login: {
      effectiveMode: mode !== 'dual' && providers === 0 ? 'local_only' : mode,
      ssoOnlyInEffect: false,
      ssoAvailable: providers > 0,
    },
    passkeys: {
      available: A(c).security.passkeysAvailable,
      required: required.length,
      requiredWithout: required.filter((u) => !(u.passkeys ?? person(c, u.id).passkeys.length)).length,
    },
    captcha: A(c).captcha,
    passwordAdmins: c.data.auth.users.filter((u) => u.role === 'admin').length,
    notices: A(c).security.notices,
  }
}

// The daily-text page's body: the interfaces people saved, and each built-in provider that is switched on, which the
// page lists among them (and cannot edit).
function dailyBody(c: Ctx) {
  const d = A(c).daily
  return { ...d, apis: [...d.apis, ...builtinApis(d.providers)] }
}

// A tenant's own interfaces: what it keeps, with the built-in ones it switched on, and whose its people get.
function tenantDailyState(c: Ctx) {
  return (A(c).tenantDaily[c.params.id] ??= { apis: [], providers: structuredClone(DAILY_PROVIDERS) })
}
function tenantDailyBody(c: Ctx): TenantDaily {
  const s = tenantDailyState(c)
  const rule = A(c).tenantRules[c.params.id]?.['daily.useSiteApis']
  const useSiteApis = (rule?.rules?.[0]?.value ?? rule?.value) !== false
  const apis = [...s.apis, ...builtinApis(s.providers)]
  const source = apis.some((a) => a.enabled) ? 'own' : useSiteApis ? 'site' : 'none'
  return {
    knownLanguages: A(c).daily.knownLanguages,
    languages: ['zh-Hans', 'en'],
    apis,
    providers: s.providers,
    source,
    useSiteApis,
    maxApis: 20,
  }
}

// The built-in providers that are switched on, as the page lists them among the interfaces (and cannot edit).
function builtinApis(providers: AdminDailyBody['providers']): DailyApi[] {
  return providers
    .filter((p) => p.enabled)
    .map((p): DailyApi => ({
      id: p.id,
      name: p.name,
      lang: p.languages[0] ?? '',
      url: '',
      headers: [],
      text: '',
      source: '',
      author: '',
      link: '',
      refresh: p.refresh,
      refreshMinutes: p.minutes,
      skipNew: p.skipNew,
      rps: p.rps,
      enabled: true,
      builtin: true,
      languages: p.languages,
      langMap: {},
    }))
}

function groupView({ members, spaceRefs, ...g }: GroupRec): Group {
  return { ...g, people: members.length, spaces: spaceRefs.length }
}

function storagePerson(c: Ctx, u: UserRec): StoragePerson {
  return {
    user: { ...who(u), disabled: u.disabled },
    tenant: u.tenant?.id ?? DEFAULT_TENANT,
    created: u.created,
    lastActive: u.created,
    firstWrite: null,
    dormant: false,
    connected: false,
    spaces: spacesOf(c).length,
    remoteSpaces: 0,
    evictedSpaces: 0,
    pinnedSpaces: 0,
    graceSpaces: 0,
    overdueSpaces: 0,
    usageBytes: 0,
    heldBytes: 0,
    measuredAt: null,
  }
}
