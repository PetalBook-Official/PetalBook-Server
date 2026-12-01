// The organizations a fixture person acts in (docs/api.md, "The current organisation"): their memberships, the one a
// request names (X-PetalBook-Tenant), the one the session last chose, and which spaces and tokens belong to which. A
// person in no organization has the personal home alone, so everything that does not set up organizations behaves as
// before: nothing is filtered and the header is only ever the home's.

import type { UserTenant } from '../types.ts'
import type { FixtureData, SpaceData } from './data/model.ts'
import { Refusal, type Ctx } from './kit.ts'

export const HOME_ID = '0000000000'

// The memberships a person has (suspended ones too, with their state), by organization name.
export function membershipsOf(d: FixtureData, userId: string): UserTenant[] {
  const out: UserTenant[] = []
  for (const [id, members] of Object.entries(d.admin.members)) {
    const m = members.find((x) => x.userId === userId)
    const tenant = d.admin.tenants.find((x) => x.id === id)
    if (m && tenant) out.push({ id, slug: tenant.slug, name: tenant.name, role: m.role, state: m.state })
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
