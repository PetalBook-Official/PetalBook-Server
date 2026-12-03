import type { DashboardKind } from '@/api/types'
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

// Where one sample row goes: its own page when it has one, else the list it is in.
export function rowPath(kind: DashboardKind, id: string, site: boolean, path: PathFn): string {
  if (kind === 'tenantsOver' && site) return adminTenantPath(id)
  return viewAllPath(kind, site, path)
}
