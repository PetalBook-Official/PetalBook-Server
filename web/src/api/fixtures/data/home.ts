// What the administration's home is made of in the fixtures: the problems it points at, the people near a limit, the
// sensitive actions, and 30 days of history. The route (routes/home.ts) shapes them by the scope and the keys of the
// caller, as the server does; nothing here is computed from the other fixture records, so a scene says exactly what it
// wants shown. `homeWithProblems` is the scene that has something wrong everywhere, `homeClean` the one with nothing
// wrong (the history stays: the charts are not a problem).

import type { DashboardKind } from '../../types.ts'
import type { FixtureData } from './model.ts'

export const HOME_DAYS = 30

export interface HomeProblem {
  // A tenant's id or slug; '' for the server's own (the mail, a provider, a token).
  tenant: string
  id: string
  name: string
  detail?: string
  at?: string
}

export interface HomeData {
  problems: Partial<Record<DashboardKind, HomeProblem[]>>
  // The people over a limit or near one.
  marked: { user: { id: string; username: string; name: string }; tenant: string; over: string[]; near: string[] }[]
  sensitive: {
    tenant: string
    id: string
    at: string
    kind: string
    category: string
    capacity: string | null
    actor: string | null
    username: string
    // Only the server's own administrators see it.
    siteOnly?: boolean
  }[]
  // The last 30 days, oldest first; null is a day without a row.
  series: Record<'bytes' | 'spaces' | 'people' | 'activePeople' | 'edits', (number | null)[]>
  api7d: number
  mcp7d: number
  projection: { key: string; reachOn: string; basisDays: number } | null
  siteHeldBytes: number
  assetCacheBytes: number
  clonesBudget: number | null
}

const days = (f: (i: number) => number | null) => Array.from({ length: HOME_DAYS }, (_, i) => f(i))

// A server nobody has used: no history, no problems.
export function emptyHome(): HomeData {
  const gap = days(() => null)
  return {
    problems: {},
    marked: [],
    sensitive: [],
    series: { bytes: gap, spaces: gap, people: gap, activePeople: gap, edits: gap },
    api7d: 0,
    mcp7d: 0,
    projection: null,
    siteHeldBytes: 0,
    assetCacheBytes: 0,
    clonesBudget: null,
  }
}

// Thirty days of use, with a week before the counting of active people began (gaps) and a weekend dip.
export function homeHistory(d: FixtureData) {
  const weekend = (i: number) => (i % 7 === 5 || i % 7 === 6 ? 0.4 : 1)
  d.admin.home.series = {
    bytes: days((i) => Math.round(2.1e9 + i * 0.07e9 + (i % 5) * 0.01e9)),
    spaces: days((i) => 12 + Math.floor(i / 4)),
    people: days((i) => 8 + Math.floor(i / 6)),
    activePeople: days((i) => (i < 7 ? null : Math.round(6 * weekend(i)))),
    edits: days((i) => (i < 7 ? null : Math.round(140 * weekend(i) + (i % 4) * 9))),
  }
  d.admin.home.api7d = 1840
  d.admin.home.mcp7d = 212
  d.admin.home.siteHeldBytes = 6.4e9
  d.admin.home.assetCacheBytes = 1.2e9
  d.admin.home.clonesBudget = 20e9
}

const AT = '2026-12-01T09:30:00Z'

// The scene that has something wrong in every place the home looks: a space whose sync failed, one unreachable and one
// whose content was set aside; a mail failure; a certificate and a token about to end; a domain, a job and a tenant in
// trouble; people near or over a limit; and sensitive actions in each tenant.
export function homeWithProblems(d: FixtureData) {
  homeHistory(d)
  const h = d.admin.home
  const spaceName = d.spaces[0]?.info.name ?? '团队'
  h.problems = {
    syncFailed: [
      { tenant: 'default', id: '01SPFAIL01', name: spaceName, detail: 'auth', at: AT },
      { tenant: 'acme', id: '01SPFAIL02', name: 'Acme 手册', detail: 'hostkey', at: AT },
    ],
    remoteOffline: [{ tenant: 'acme', id: '01SPOFFL01', name: 'Acme roadmap', at: AT }],
    contentSetAside: [{ tenant: 'default', id: '01SPASID01', name: '读书笔记', detail: 'rescued', at: AT }],
    pastDeadline: [{ tenant: 'default', id: '3', name: '3' }],
    mailNotSent: [
      { tenant: '', id: 'site', name: 'site', detail: 'connection refused', at: AT },
      { tenant: 'acme', id: 'sender', name: 'sender', detail: 'authentication failed', at: AT },
    ],
    certificateExpiring: [
      { tenant: '', id: 'campus', name: 'Campus login', at: '2026-12-14T00:00:00Z' },
      { tenant: 'acme', id: 'acme-saml', name: 'Acme SAML', at: '2026-12-20T00:00:00Z' },
    ],
    repoProviderFailing: [{ tenant: '', id: 'github', name: 'GitHub', detail: 'the app is suspended', at: AT }],
    tokenExpiring: [{ tenant: 'default', id: '01TKDEMO01', name: '同步脚本', at: '2026-12-06T00:00:00Z' }],
    domainTrouble: [{ tenant: 'acme', id: 'acme.example', name: 'acme.example', detail: 'lapsed', at: AT }],
    jobsFailed: [{ tenant: 'acme', id: '01JBFAIL01', name: 'Acme 导出', detail: 'export', at: AT }],
    tenantsOver: [{ tenant: 'acme', id: 'acme', name: 'Acme', detail: 'bytes' }],
    orgOver: [{ tenant: 'acme', id: 'bytes', name: 'bytes' }],
    joinRequests: [{ tenant: 'acme', id: '01JRQ00001', name: 'Joe', detail: 'acme.example', at: AT }],
  }
  h.marked = [
    { user: { id: '01FXMEMBR2', username: 'dave', name: '戴夫' }, tenant: 'default', over: [], near: ['bytes'] },
    { user: { id: '01FXMEMBR1', username: 'carol', name: '卡罗尔' }, tenant: 'acme', over: ['spaces'], near: [] },
  ]
  h.sensitive = [
    {
      tenant: 'default',
      id: '01AUD0003',
      at: AT,
      kind: 'role_granted',
      category: 'admin',
      capacity: 'site_admin',
      actor: '01FXADMIN',
      username: 'admin',
    },
    {
      tenant: 'acme',
      id: '01AUD0002',
      at: '2026-12-01T08:00:00Z',
      kind: 'member_changed',
      category: 'admin',
      capacity: 'tenant_admin',
      actor: '01FXADMIN',
      username: 'admin',
    },
    {
      tenant: '',
      id: '01AUD0001',
      at: '2026-11-30T08:00:00Z',
      kind: 'provider_changed',
      category: 'security',
      capacity: 'site_admin',
      actor: '01FXADMIN',
      username: 'admin',
      siteOnly: true,
    },
  ]
  h.projection = { key: 'bytes', reachOn: '2027-03-01', basisDays: 23 }
}

// The scene with nothing wrong: the same history, and no problem, no one near a limit and no sensitive action.
export function homeClean(d: FixtureData) {
  homeHistory(d)
  d.admin.home.problems = {}
  d.admin.home.marked = []
  d.admin.home.sensitive = []
  d.admin.home.projection = null
}
