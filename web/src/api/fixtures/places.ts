// The organizations a fixture person acts in (docs/api.md, "The current organisation"): their memberships, the one a
// request names (X-PetalBook-Tenant), the one the session last chose, and which spaces and tokens belong to which. A
// person in no organization has the personal home alone, so everything that does not set up organizations behaves as
// before: nothing is filtered and the header is only ever the home's.

import type { UserTenant } from '../types.ts'
import type { FixtureData, SpaceData } from './data/model.ts'
import { Refusal, type Ctx } from './kit.ts'

export const HOME_ID = '0000000000'

// The routes an emergency proof reaches (the server's emergencyRoutes): the organisation's own administration.
const EMERGENCY_REACHES = [
  /^\/api\/admin\/tenants\/[^/]+(\/(overview|settings|secrets|domains|join-requests|members|providers)(\/.*)?)?$/,
  /^\/api\/admin\/(audit(\/.*)?|confirm|members\/batch)$/,
  /^\/api\/invites(\/.*)?$/,
]

// The memberships a person has (suspended ones too, with their state), by organization name.
export function membershipsOf(d: FixtureData, userId: string): UserTenant[] {
  const out: UserTenant[] = []
  for (const [id, members] of Object.entries(d.admin.members)) {
    const m = members.find((x) => x.userId === userId)
    const tenant = d.admin.tenants.find((x) => x.id === id)
    const verify = m?.state === 'active' ? d.auth.gates?.[id] : undefined
    if (m && tenant)
      out.push({
        id,
        slug: tenant.slug,
        name: tenant.name,
        role: m.role,
        state: m.state,
        ...(verify ? { verify } : {}),
      })
  }
  return out.sort((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id))
}

const activeIds = (d: FixtureData, userId: string) =>
  membershipsOf(d, userId)
    .filter((m) => m.state === 'active')
    .map((m) => m.id)

// The tenant a request acts in: the one it names (id or slug; one that is not the person's is a 404, as for one that
// does not exist), else the session's last choice while it is still theirs, else the first organization they are in
// (the personal home when they are in none).
export function currentTenantOf(d: FixtureData, userId: string, header: string | null | undefined): string {
  const ids = activeIds(d, userId)
  const named = header?.trim()
  if (named) {
    const id = named === HOME_ID ? HOME_ID : (d.admin.tenants.find((t) => t.id === named || t.slug === named)?.id ?? '')
    if (id !== HOME_ID && !ids.includes(id)) throw new Refusal(404, 'not_found', 'No such tenant.')
    return id
  }
  const kept = d.auth.currentTenant
  if (kept && (kept === HOME_ID || ids.includes(kept))) return kept
  return ids[0] ?? HOME_ID
}

// What the request acts in, for a route that has a signed-in person.
export function actingTenant(c: Ctx): string {
  const who = c.data.auth.signedIn
  return who ? currentTenantOf(c.data, who, c.headers?.get('x-petalbook-tenant')) : HOME_ID
}

// The tenant a space belongs to (the personal home when it names none).
export const tenantOfSpace = (s: SpaceData) => s.tenant ?? HOME_ID

// The tenant of the space with an id (the personal home's when it is not one the fixture holds).
export const tenantOfId = (d: FixtureData, id: string) => {
  const s = d.spaces.find((x) => x.info.id === id)
  return s ? tenantOfSpace(s) : HOME_ID
}

// Whether lists are cut by tenant: only for a person who is in an organization.
export const inOrganisations = (d: FixtureData, userId: string | null) =>
  userId !== null && membershipsOf(d, userId).length > 0

// The routes a session uses whatever the organization the request names asks of it: what the app needs to show the
// verification step and to take it (the server's proofFree, and its public routes).
const GATE_FREE =
  /^\/api\/(session|meta|login|logout|setup|captcha|session\/tenant|session\/verify\/.*|session\/emergency\/.*|account|account\/passkeys(\/.*)?|auth\/.*|invites\/(check|accept)|register.*|password\/.*|email\/confirm)$/

// The refusal of a request that acts in an organization the session has not proved itself to: the tenant it names
// (X-PetalBook-Tenant, else the session's choice), the tenant of the space in its path, or the tenant its path
// names. Nothing when no organization asks anything.
export function gateOfRequest(d: FixtureData, path: string, header: string | null | undefined): Refusal | null {
  const gates = d.auth.gates
  const who = d.auth.signedIn
  if (!gates || !who || Object.keys(gates).length === 0 || GATE_FREE.test(path)) return null
  const space = /^\/api\/spaces\/([^/]+)/.exec(path)?.[1]
  const named = /^\/api\/admin\/tenants\/([^/]+)/.exec(path)?.[1]
  let acting: string
  try {
    acting = space ? tenantOfId(d, decodeURIComponent(space)) : currentTenantOf(d, who, header)
  } catch {
    return null // a tenant that is not theirs: the route answers that
  }
  for (const id of [acting, named]) {
    const v = id ? gates[id] : undefined
    if (!v || !membershipsOf(d, who).some((m) => m.id === id && m.state === 'active')) continue
    if (v.code === 'emergency_scope' && EMERGENCY_REACHES.some((r) => r.test(path))) continue
    return new Refusal(
      v.code === 'session_expired_for_tenant' ? 401 : 403,
      v.code,
      'This organization asks for a verification first.',
      {
        tenant: id,
        ...(v.start ? { start: v.start } : {}),
        verify: v,
      },
    )
  }
  return null
}
