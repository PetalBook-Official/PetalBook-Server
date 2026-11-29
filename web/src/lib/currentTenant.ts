// The organisation this tab acts in (docs/api.md, "The current organisation"). Every request of the app names it in the
// header X-PetalBook-Tenant, and the server checks it against the person's memberships (a tenant that is not theirs is
// a 404, as for one that does not exist). The personal home is the default tenant. The value is the tab's own: two tabs
// may act in two organisations at once, and each has its own cache (lib/tenantClient).
//
// Unset (null) before the session is known and while nobody is signed in: the first read of the session names none,
// and the server answers with the person's last choice (PUT /api/session/tenant). The one who decides the value is
// TenantProvider, which sets it before it renders what makes the requests.

export const TENANT_HEADER = 'X-PetalBook-Tenant'
// The personal home's id: the server's default tenant.
export const HOME_TENANT = '0000000000'

let current: string | null = null

export function currentTenantId(): string | null {
  return current
}

// Sets the organisation the requests made from now on carry (null: none).
export function adoptCurrentTenantId(id: string | null): void {
  current = id
}

// The header a request carries now, if the tab has a current organisation.
export function tenantHeader(): Record<string, string> {
  return current ? { [TENANT_HEADER]: current } : {}
}
