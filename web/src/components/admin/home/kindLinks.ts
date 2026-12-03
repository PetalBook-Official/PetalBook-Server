import type { DashboardKind, PermissionKey } from '@/api/types'
import { adminTenantPath, type AdminSection } from '@/lib/urls'

// Where "View all" of each kind goes. The server answers kinds, never paths: this is the one place that knows where
// the console keeps each list. `path` builds an address inside the scope the page is in (`/admin/...` or
// `/admin/t/<id>/...`); the query seeds the filter of the page it opens.
export type PathFn = (section?: AdminSection, tab?: string) => string

export function viewAllPath(kind: DashboardKind, site: boolean, path: PathFn): string {
  switch (kind) {
    case 'syncFailed':
      return `${path('spaces', 'all')}?remote=error`
    case 'remoteOffline':
      return `${path('spaces', 'all')}?remote=offline`
    case 'contentSetAside':
      return `${path('spaces', 'all')}?remote=rescued`
    case 'pastDeadline':
      return `${path('spaces', 'all')}?filter=overdue`
    case 'mailNotSent':
      return site ? path('mail', 'mail') : path('settings', 'mail')
    case 'certificateExpiring':
      return site ? path('security', 'providers') : path('settings', 'signin')
    case 'repoProviderFailing':
      return path('storage', 'connections')
    case 'tokenExpiring':
      return path('security', 'access')
    case 'domainTrouble':
      return site ? path('tenants', 'domains') : path('settings', 'signin')
    case 'jobsFailed':
      // There is no page of jobs: they are followed where they were started.
      return path('storage', 'manage')
    case 'tenantsOver':
      return path('tenants', 'tenants')
    case 'orgOver':
      return path('storage', 'usage')
    case 'joinRequests':
      return path('users', 'all')
  }
}

// The key of the page viewAllPath opens (the key of the list that page reads, internal/api/routes.go): a card's "View
// all" and its rows' links are shown only to whom holds it. It is not always the card's own key: the count of spaces past
// the remote deadline is a storage counter, its list is the spaces'.
export function viewAllKey(kind: DashboardKind, site: boolean): PermissionKey {
  switch (kind) {
    case 'syncFailed':
    case 'remoteOffline':
    case 'contentSetAside':
    case 'pastDeadline':
      return 'tenant.spaces.read'
    case 'mailNotSent':
      return site ? 'site.mail.manage' : 'tenant.mail.manage'
    case 'certificateExpiring':
      return site ? 'site.signin.manage' : 'tenant.signin.manage'
    case 'repoProviderFailing':
      return 'site.connections.manage'
    case 'tokenExpiring':
      return 'tenant.tokens.read'
    case 'domainTrouble':
      return site ? 'site.tenants.manage' : 'tenant.domains.manage'
    case 'jobsFailed':
      return 'tenant.storage.read'
    case 'tenantsOver':
      return 'site.tenants.manage'
    case 'orgOver':
      return 'tenant.usage.read'
    case 'joinRequests':
      return 'tenant.users.read'
  }
}

// Where one sample row goes: its own page when it has one, else the list it is in.
export function rowPath(kind: DashboardKind, id: string, site: boolean, path: PathFn): string {
  if (kind === 'tenantsOver' && site) return adminTenantPath(id)
  return viewAllPath(kind, site, path)
}
