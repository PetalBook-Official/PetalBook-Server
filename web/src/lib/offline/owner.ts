// Whose a copy on this device is: a person's copies are kept per organisation (docs/design/3-7.md, "As built in PR 10").
// What one organisation's pages stored is never read or synced under another, switching organisations wipes nothing,
// and an organisation the person is no longer in, or must verify themselves to again, keeps no copy.
//
// The first argument of every function of this folder that says `user` is an owner: the person's id alone (single-user
// mode, which has no organisations), or the person and an organisation, `<person>~<organisation>`. Ids are letters and
// digits, so the separator never appears in either.

import { currentTenantId } from '@/lib/currentTenant'
import { currentUserId } from '@/api/client'

const SEP = '~'

export const ownerOf = (user: string, tenant: string | null | undefined): string =>
  tenant ? `${user}${SEP}${tenant}` : user
export const isOwnerOf = (owner: string, user: string): boolean => owner === user || owner.startsWith(user + SEP)
// The organisation of an owner; null for a person's own id (copies of single-user mode, or made before copies were kept
// per organisation, which belong to no organisation).
export const tenantOfOwner = (owner: string): string | null => {
  const i = owner.indexOf(SEP)
  return i < 0 ? null : owner.slice(i + SEP.length)
}

// The organisations whose copies this tab may read, store and sync: the personal home and the organisations that ask
// nothing more of the session. `undefined` while nothing has said (single-user mode, a test of one component): all.
// The empty set for a session that stores nothing: one for a single organisation (scoped), whose copies are not its
// business. Set by TenantProvider from the session.
let allowed: ReadonlySet<string> | undefined
export function setOfflineAllowed(tenants: ReadonlySet<string> | undefined): void {
  allowed = tenants
}
export const offlineAllowedIn = (tenant: string | null): boolean =>
  allowed === undefined || tenant === null || allowed.has(tenant)

// The owner of what this tab reads and stores now; null when the organisation it is in keeps no copies here.
export function currentOwner(): string | null {
  return ownerIn(currentTenantId())
}

// The owner of the copies of tenant (the organisation a request was made for); null when it keeps no copies here.
export function ownerIn(tenant: string | null): string | null {
  const user = currentUserId()
  if (!user) return null
  return offlineAllowedIn(tenant) ? ownerOf(user, tenant) : null
}

// The same for a component, given the signed-in person's id and the organisation of the query client it is under
// (lib/tenantClient; the tab's when it has none): undefined when nobody is signed in or the organisation keeps no
// copies. The component renders again when the organisation changes, which is when this changes.
export function ownerFor(user: string | undefined, tenant?: string | null): string | undefined {
  if (!user) return undefined
  const where = tenant === undefined ? currentTenantId() : tenant
  return offlineAllowedIn(where) ? ownerOf(user, where) : undefined
}
