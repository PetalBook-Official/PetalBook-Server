// The administration's home (GET /api/admin/dashboard). Unlike most of the console's fixtures it answers by the keys the
// caller holds in the scope they ask in, because that is what the page is: a block the caller may not read is absent,
// an organisation's scope has the organisation's own problems only, and the server's block is the site's alone. The
// records are data/home.ts; the rules mirror internal/api/dashboard.go.

import type {
  Dashboard,
  DashboardItem,
  DashboardKind,
  DashboardLimit,
  DashboardRef,
  PermissionKey,
  Tenant,
} from '../../types.ts'
import { DEFAULT_TENANT } from '../data/admin.ts'
import { HOME_DAYS, type HomeProblem } from '../data/home.ts'
import { Refusal, rfc3339, type Ctx, type Route } from '../kit.ts'

const SAMPLE = 5
const CAP = 100
type Key = PermissionKey

// The keys that open the home (the route's: any one of them; no site key, as in the console's HOME_KEYS).
export const HOME_ROUTE_KEYS: Key[] = [
  'tenant.settings.read',
  'tenant.users.read',
  'tenant.users.manage',
  'tenant.spaces.read',
  'tenant.storage.read',
  'tenant.usage.read',
  'tenant.tokens.read',
  'tenant.bulk.run',
  'tenant.data.export',
  'tenant.recycle.read',
]

// A purge of the audit is the site's job: an organisation's home never lists it, so its key checks nothing there.
const JOB_KEYS: Key[] = ['tenant.bulk.run', 'tenant.data.export', 'tenant.recycle.read', 'site.audit.purge']
const ORG_JOB_KEYS: Key[] = ['tenant.bulk.run', 'tenant.data.export', 'tenant.recycle.read']

// Which key a kind needs in each kind of scope; every one must be held (a list of lists: any of the inner ones).
const NEEDS: Record<DashboardKind, { site?: Key[][]; org?: Key[][] }> = {
  syncFailed: { site: [['tenant.spaces.read']], org: [['tenant.spaces.read']] },
  remoteOffline: { site: [['tenant.spaces.read']], org: [['tenant.spaces.read']] },
  contentSetAside: { site: [['tenant.spaces.read']], org: [['tenant.spaces.read']] },
  pastDeadline: { site: [['tenant.storage.read']], org: [['tenant.storage.read']] },
  mailNotSent: { site: [['site.mail.manage']], org: [['tenant.mail.manage', 'tenant.audit.read']] },
  certificateExpiring: { site: [['site.signin.manage']], org: [['tenant.signin.manage']] },
  repoProviderFailing: { site: [['site.connections.manage']] },
  tokenExpiring: { site: [['tenant.tokens.read']] },
  domainTrouble: { site: [['site.tenants.manage']], org: [['tenant.domains.manage']] },
  jobsFailed: { site: [JOB_KEYS], org: [ORG_JOB_KEYS] },
  tenantsOver: { site: [['site.tenants.manage']] },
  orgOver: { org: [['tenant.usage.read']] },
  joinRequests: { org: [['tenant.users.manage']] },
}
const ORDER = Object.keys(NEEDS) as DashboardKind[]

const day = (ms: number) => rfc3339(ms).slice(0, 10)

export const homeRoutes: Route[] = [
  [
    'GET',
    '/api/admin/dashboard',
    (c: Ctx): Dashboard => {
      const d = c.data
      const me = d.auth.users.find((u) => u.id === d.auth.signedIn) ?? d.auth.users[0]
      const mine = me.permissions ?? []
      const scope = /^tenant:(.+)$/.exec(c.headers?.get('petalbook-scope') ?? '')?.[1] ?? null
      // Inside a scope the person holds what that scope gives them: the keys listed for it, else the tenant keys they hold.
      const keys: Key[] = scope ? (d.admin.scopeKeys[scope] ?? mine.filter((k) => !k.startsWith('site.'))) : mine
      const site = scope === null && mine.includes('site.tenants.manage')
      const held = (k: Key) => keys.includes(k)
      if (!HOME_ROUTE_KEYS.some(held)) throw new Refusal(403, 'forbidden', 'Only an administrator may do that.')
      const tenants = d.admin.tenants
      const tenantOf = (key: string): Tenant | undefined => tenants.find((t) => t.id === key || t.slug === key)
      const here = site ? null : (tenantOf(scope ?? me.tenant?.id ?? DEFAULT_TENANT) ?? tenants[0])
      const home = d.admin.home
      const auditOn = d.features['features.tenantAudit'] !== false
      // A tenant key opens a feature-bound list only where the feature is on, unless it is held across the site.
      const canAudit = held('tenant.audit.read') && (site || auditOn)
      const ok = (needs: Key[][] | undefined) => needs !== undefined && needs.every((any) => any.some(held))
      const mailNeeds = (kind: DashboardKind) => {
        if (kind !== 'mailNotSent' || site) return true
        return held('tenant.mail.manage') || canAudit
      }

      const ref = (kind: DashboardKind, p: HomeProblem): DashboardRef => {
        const t = site && p.tenant ? tenantOf(p.tenant) : undefined
        return {
          // A tenant over a limit is named by its id, as the server does.
          id: kind === 'tenantsOver' ? (tenantOf(p.id)?.id ?? p.id) : p.id,
          name: p.name,
          ...(t ? { tenant: { id: t.id, name: t.name } } : {}),
          ...(p.detail ? { detail: p.detail } : {}),
          ...(p.at ? { at: p.at } : {}),
        }
      }
      const mine_ = (p: HomeProblem) => (site ? true : p.tenant !== '' && tenantOf(p.tenant)?.id === here?.id)
      const checked: DashboardKind[] = []
      const items: DashboardItem[] = []
      for (const kind of ORDER) {
        if (!ok(NEEDS[kind][site ? 'site' : 'org']) || !mailNeeds(kind)) continue
        checked.push(kind)
        const all = (home.problems[kind] ?? []).filter(mine_)
        if (all.length === 0) continue
        const count = kind === 'pastDeadline' ? Number(all[0].name) : Math.min(all.length, CAP)
        items.push({
          kind,
          count,
          more: kind !== 'pastDeadline' && all.length > CAP,
          sample: kind === 'pastDeadline' ? [] : all.slice(0, SAMPLE).map((p) => ref(kind, p)),
        })
      }

      const out: Dashboard = {
        scope: site ? 'site' : 'tenant',
        ...(here ? { tenant: { id: here.id, name: here.name } } : {}),
        at: rfc3339(c.now()),
        attention: { checked, items },
      }

      // Capacity and the activity read the same 30 days.
      const state = (used: number, limit: number | null): DashboardLimit['state'] =>
        limit === null || limit <= 0 ? 'ok' : used > limit ? 'over' : used * 10 >= limit * 9 ? 'near' : 'ok'
      const days = Array.from({ length: HOME_DAYS }, (_, i) => day(c.now() - (HOME_DAYS - 1 - i) * 86_400_000))
      if (
        held('tenant.usage.read') ||
        (site && held('site.storage.manage')) ||
        (!site && held('tenant.storage.read'))
      ) {
        const limits: DashboardLimit[] = []
        if (held('tenant.usage.read')) {
          if (site) {
            const bytes = tenants.reduce((n, t) => n + t.usage.bytes, 0)
            limits.push(
              { key: 'people', used: d.auth.users.length, limit: null, state: 'ok' },
              { key: 'spaces', used: d.spaces.length + d.admin.otherSpaces.length, limit: null, state: 'ok' },
              { key: 'bytes', used: bytes, limit: null, state: 'ok' },
            )
          } else if (here) {
            for (const key of ['people', 'spaces', 'bytes', 'pages'] as const) {
              const used = here.usage[key]
              const limit = here.quota[key]
              limits.push({ key, used, limit, state: state(used, limit) })
            }
          }
        }
        if (site && held('site.storage.manage')) {
          limits.push(
            {
              key: 'heldBytes',
              used: home.siteHeldBytes,
              limit: home.clonesBudget,
              state: state(home.siteHeldBytes, home.clonesBudget),
            },
            { key: 'assetCache', used: home.assetCacheBytes, limit: 5 * 1024 ** 3, state: 'ok' },
          )
        }
        const people = home.marked.filter((m) => site || tenantOf(m.tenant)?.id === here?.id)
        out.capacity = {
          limits,
          ...(!site && held('tenant.storage.read') ? { pinned: { used: 0, limit: 0 } } : {}),
          ...(held('tenant.usage.read')
            ? {
                people: {
                  count: Math.min(people.length, CAP),
                  more: people.length > CAP,
                  sample: people.slice(0, SAMPLE).map((m) => ({ ...m, tenant: tenantOf(m.tenant)?.id ?? m.tenant })),
                },
                series: { days, bytes: home.series.bytes, spaces: home.series.spaces, people: home.series.people },
              }
            : {}),
          projection: site || !held('tenant.usage.read') ? null : home.projection,
          measuredAt: held('tenant.usage.read') ? rfc3339(c.now() - 3_600_000) : null,
          ...(site && held('site.storage.manage') ? { diskFreeBytes: 50 * 1024 ** 3 } : {}),
        }
      }
      if (held('tenant.usage.read')) {
        out.activity = {
          days,
          activePeople: home.series.activePeople,
          edits: home.series.edits,
          apiRequests7d: home.api7d,
          mcpRequests7d: home.mcp7d,
        }
      }
      if (canAudit) {
        const rows = home.sensitive.filter((s) => (site ? true : !s.siteOnly && tenantOf(s.tenant)?.id === here?.id))
        out.sensitive = {
          items: rows.slice(0, SAMPLE).map((r) => ({
            id: r.id,
            at: r.at,
            kind: r.kind,
            category: r.category,
            capacity: r.capacity,
            actor: r.actor,
            username: r.username,
          })),
          more: rows.length > SAMPLE,
        }
      }
      if (site && held('site.status.read')) {
        out.server = {
          version: 'fixture',
          build: { commit: '3f9c2ab', time: '2026-11-25T22:48:00Z', timeKind: 'commit', modified: false },
          database: 'sqlite',
          startedAt: rfc3339(c.now() - 3 * 86_400_000),
          uptimeSeconds: 3 * 86_400,
          openSpaces: d.spaces.length,
          memory: { used: 310 * 1024 ** 2, budget: 1024 ** 3 },
          restores: { running: 0, waiting: 0 },
          rebuilds: { running: 1, waiting: 0, slots: 2 },
          diskFreeBytes: 50 * 1024 ** 3,
        }
      }
      return out
    },
  ],
]
