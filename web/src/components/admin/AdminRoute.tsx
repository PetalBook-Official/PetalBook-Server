import { Navigate, useLocation } from 'react-router'
import { TriangleAlert } from 'lucide-react'
import { ApiError } from '@/api/client'
import { useTenant } from '@/api/admin'
import { useSession } from '@/api/hooks'
import { useTenant as usePlace } from '@/components/layout/TenantProvider'
import { PageFallback } from '@/components/common'
import { NotFoundPage } from '@/pages/NotFoundPage'
import { acrossSite, administers, can, ownTenantOf } from '@/lib/access'
import { useDocumentTitle } from '@/lib/useDocumentTitle'
import { t } from '@/i18n'
import { tc } from '@/i18n/console'
import { AdminLayout } from './AdminLayout'
import { AdminPageHeader } from './AdminPageHeader'
import { AdminTabs } from './AdminTabs'
import { emergencyNav, HOME_KEYS, navFor, type NavSection } from './adminNav'
import { useConsoleFeature } from './useConsoleFeature'
import { useRolesAccess } from './roles/useRolesAccess'
import { useConsoleScopes } from './ScopeSelector'

// The tenant made with the server: its people are no organisation's (their spaces are their own).
const DEFAULT_TENANT_ID = '0000000000'
import { ScopeBanner, TenantScope, useAdminPaths } from './TenantScope'
import { TenantPage } from './TenantPage'
import { PersonPage } from './users/PersonPage'

// The administration: the sidebar's sections, each with the pages along its top, and a page of its own for each person.
// It is a route of its own, loaded only when an administrator goes there (see the gate in App.tsx), and everything on
// it is an endpoint only administrators may call. The address is `/admin/<section>/<tab>` or `/admin/user/<id>/<tab>`;
// the older `/admin/manage`, `/admin/recycle`, `/admin/access` and `/admin/usage` open in their new place.
//
// A site administrator may manage one tenant as its administrator: the same console under `/admin/t/<id>/...`, in that
// tenant's scope (docs/design/3-6-c.md section 5): the same pages a tenant's administrator has, every request carrying
// the scope header, and a bar on top that says so and leads out. A tenant's own page for the site is
// `/admin/tenants/<id>/<tab>`.
export default function AdminRoute() {
  const { pathname } = useLocation()
  const parts = pathname
    .split('/')
    .filter(Boolean)
    .slice(1)
    .map((s) => decodeURIComponent(s))
  const scoped = parts[0] === 't' && parts[1] !== undefined
  const scope = scoped ? parts[1] : null
  const rest = scoped ? parts.slice(2) : parts
  const user = useSession().data?.user
  const siteUser = acrossSite(user)
  const scopes = useConsoleScopes()
  // A session that holds an organization by its emergency proof has that organization's console and no other: the list
  // of places it may administer is not open to it, so the address is the organization's own.
  const forced = usePlace().emergency?.tenant ?? null
  if (forced !== null && scope !== forced)
    return <Navigate to={['/admin', 't', encodeURIComponent(forced), ...(scoped ? rest : parts)].join('/')} replace />
  // Who is not a site administrator may enter the scope of a tenant they hold a role in besides their own (the list
  // of scopes says which); their own tenant is their console already, and any other is an address that leads there.
  if (scope !== null && !siteUser && forced === null) {
    if (scopes.isPending) return <PageFallback />
    // Their own tenant is their console without a scope only while they administer it: someone who holds a role
    // there and administers it only through the list of scopes stays in the scope (the other way, to "/admin", would
    // send them straight back here: a loop that never settles).
    const own = scope === ownTenantOf(user)?.id
    const listed = scopes.data?.some((s) => s.kind === 'tenant' && s.id === scope)
    if (!listed || (own && administers(user))) return <Navigate to={['/admin', ...rest].join('/')} replace />
  }
  // Someone who administers nothing in their own tenant, only others (a role there), lands in the first of them.
  if (scope === null && !administers(user)) {
    if (scopes.isPending) return <PageFallback />
    const first = scopes.data?.find((s) => s.kind === 'tenant' && s.id)
    if (first?.id) return <Navigate to={['/admin', 't', encodeURIComponent(first.id), ...rest].join('/')} replace />
  }
  return (
    <TenantScope tenant={scope}>
      <Console scope={scope} segments={rest} siteUser={siteUser} />
    </TenantScope>
  )
}

function Console({ scope, segments, siteUser }: { scope: string | null; segments: string[]; siteUser: boolean }) {
  const [first, second, third] = segments
  const { path } = useAdminPaths()
  // A site administrator acting in a tenant: asked of the site's own session (inside the scope the session is the scope's).
  const actsAsSite = siteUser
  const site = actsAsSite && scope === null
  const tenant = useTenant(scope)
  const me = useSession().data?.user
  const ownTenant = ownTenantOf(me)
  const ownTenantName = ownTenant?.name
  // An organisation's console: a tenant's (its own administrator's, or a site administrator's in its scope), not the
  // default tenant's, which is no organisation.
  const org =
    !site &&
    (scope !== null ? scope !== DEFAULT_TENANT_ID : ownTenant !== undefined && ownTenant.id !== DEFAULT_TENANT_ID)
  // The audit log is the console's tenant's only while the site gives it (features.tenantAudit): a tenant's own
  // administrator's, and a site administrator's in that tenant's scope; the whole site's console always has it.
  const auditOff = useConsoleFeature('features.tenantAudit') === false && !site
  // A session that holds the organization by its emergency proof is offered its administration only.
  const holding = usePlace().emergency !== null
  // The roles page is the organisation's, while roles are on and the person may read them.
  const roles = useRolesAccess()
  // The home is for whoever holds a key that opens one of its blocks (what the route admits, inside this scope), and
  // never for an emergency proof, which does not reach it.
  const homeOn = !holding && HOME_KEYS.some((k) => can(me, k))
  const sections = (holding ? emergencyNav : (s: NavSection[]) => s)(
    navFor(site, org).filter(
      (s) => (s.key !== 'audit' || !auditOff) && (s.key !== 'roles' || roles.available) && (s.key !== 'home' || homeOn),
    ),
  )
  const person = first === 'user' && second !== undefined
  // A tenant's own page: `/admin/tenants/<id>/<tab>`; the section's own pages are tenants, plans and domains.
  const ofTenant =
    site && first === 'tenants' && second !== undefined && !['tenants', 'plans', 'domains'].includes(second)
  // The console's own address is the home (when it is offered); the first section otherwise.
  const section = person ? sections.find((s) => s.key === 'users') : sections.find((s) => s.key === (first ?? 'home'))
  const tabs = section?.tabs ?? []
  const tab = person || ofTenant ? undefined : (tabs.find((x) => x.key === second) ?? tabs[0])
  useDocumentTitle(
    `${(person || ofTenant ? section?.label : tab && tabs.length > 1 ? `${tab.label} · ${section?.label}` : section?.label) ?? tc.title} · ${tc.title} · ${t.appName}`,
  )

  // A tenant that is not there (or not this person's to manage) is an address that does not exist.
  if (scope !== null && tenant.isError && tenant.error instanceof ApiError && tenant.error.status === 404)
    return <NotFoundPage />
  if (scope !== null && tenant.isPending) return <PageFallback />
  // A link to the roles page waits until it is known whether roles are on, rather than being sent away at once.
  if (!section && first === 'roles' && roles.pending) return <PageFallback />
  // /admin/home is the home's own address, /admin.
  if (first === 'home' && section) return <Navigate to={path('home')} replace />
  if (!section) return <Navigate to={path(sections[0]?.key)} replace />
  // A person's page is their account's, which only the site's administrators act on: an organization's console lists
  // its members and has no page of a person (3.7).
  if (person && scope !== null) return <Navigate to={path('users')} replace />
  if (!person && !ofTenant && second !== undefined && tab?.key !== second)
    return <Navigate to={path(section.key)} replace />
  if (!person && !ofTenant && third !== undefined) return <Navigate to={path(section.key, tab?.key)} replace />

  return (
    <AdminLayout
      sections={sections}
      active={section.key}
      // A site administrator acting as a tenant's says so, and leads out to its page; a tenant's own administrator is in their console, not acting.
      banner={scope !== null && actsAsSite ? <ScopeBanner tenantId={scope} name={tenant.data?.name} /> : undefined}
    >
      {person ? (
        <PersonPage id={second} tab={third} />
      ) : ofTenant ? (
        <TenantPage id={second} tab={third} />
      ) : (
        <AdminPageHeader
          title={section.label}
          description={pageHelp(`${section.key}/${tab?.key}`, site, scope !== null ? tenant.data?.name : ownTenantName)}
        >
          {tabs.length > 1 && (
            <AdminTabs
              tabs={tabs.map((x) => ({ key: x.key, label: x.label, to: path(section.key, x.key) }))}
              active={tab?.key}
            />
          )}
          {org && scope !== null && tenant.data?.emergencyWarning && <EmergencyWarning />}
          <div className="min-w-0 animate-in duration-150 fade-in-0" key={`${section.key}/${tab?.key}`}>
            {tab?.render()}
          </div>
        </AdminPageHeader>
      )}
    </AdminLayout>
  )
}

// The organization requires single sign-on and has no ready emergency account: said on every page of its console, as
// nobody could get in to manage it if the identity provider failed.
function EmergencyWarning() {
  return (
    <div
      role="alert"
      data-slot="emergency-warning"
      className="mb-3 flex min-w-0 items-start gap-2 rounded-lg border border-destructive/50 bg-destructive/10 p-3 text-sm"
    >
      <TriangleAlert className="mt-0.5 size-4 shrink-0 text-destructive" aria-hidden="true" />
      <div className="min-w-0 space-y-1">
        <p className="font-medium break-words text-destructive">{tc.emergencyWarning.title}</p>
        <p className="break-words text-muted-foreground">{tc.emergencyWarning.body}</p>
      </div>
    </div>
  )
}

// A page's line of help: in a tenant (its own administrator, or the site's in its scope) the pages that speak of the
// whole server speak of the tenant.
function pageHelp(key: string, site: boolean, tenantName: string | undefined): string | undefined {
  const inTenant = site ? undefined : tc.pageHelpTenant[key]
  return inTenant ? inTenant(tenantName) : (tc.pageHelp as Record<string, string>)[key]
}
