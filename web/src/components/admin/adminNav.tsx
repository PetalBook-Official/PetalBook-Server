import { lazy, Suspense, type ComponentType, type ReactNode } from 'react'
import {
  Activity,
  BadgeCheck,
  Building2,
  Database,
  FileText,
  Layers,
  LayoutDashboard,
  LayoutGrid,
  Mail,
  Quote,
  Shield,
  Users,
  UsersRound,
} from 'lucide-react'
import { PageFallback } from '@/components/common'
import type { PermissionKey } from '@/api/types'
import { tc } from '@/i18n/console'
import { tdom } from '@/i18n/domains'
import { tm } from '@/i18n/mail'
import type { AdminSection } from '@/lib/urls'
import { GroupsPanel } from './GroupsPanel'
import { SettingsPanel } from './SettingsPanel'
import { SpacesPanel } from './SpacesPanel'
import { StatusPanel } from './StatusPanel'
import { TenantsPanel } from './TenantsPanel'
import { UsagePanel } from './UsagePanel'
import { HomePanel } from './home/HomePanel'
import { InvitesPanel } from './users/InvitesPanel'
import { UsersList } from './users/UsersList'

// The administration's chunks: the daily text's page is the biggest and the least visited; the security pages carry
// the providers and the audit log; the storage ones the rules and the connections.
const lazyNamed = <K extends string>(load: () => Promise<Record<K, ComponentType>>, name: K) =>
  lazy(() => load().then((m) => ({ default: m[name] })))
const DailyPanel = lazyNamed(() => import('./DailyPanel'), 'DailyPanel')
const ManagePanel = lazyNamed(() => import('./manage/ManagePanel'), 'ManagePanel')
const DeletedPeople = lazy(() => import('./manage/RecyclePanel').then((m) => ({ default: m.DeletedPeople })))
const DeletedSpaces = lazy(() => import('./manage/RecyclePanel').then((m) => ({ default: m.DeletedSpaces })))
const AccessPanel = lazyNamed(() => import('./AccessPanel'), 'AccessPanel')
const StorageRules = lazyNamed(() => import('./StorageRules'), 'StorageRules')
const ConnectionsSection = lazyNamed(() => import('./ConnectionsSection'), 'ConnectionsSection')
const OrgGitHub = lazyNamed(() => import('./OrgGitHub'), 'OrgGitHub')
const OrgStorageTarget = lazyNamed(() => import('./OrgStorageTarget'), 'OrgStorageTarget')
const MailPanel = lazyNamed(() => import('./MailPanel'), 'MailPanel')
const OrgMail = lazyNamed(() => import('./TenantMail'), 'OrgMail')
const OrgCaptcha = lazyNamed(() => import('./TenantCaptcha'), 'OrgCaptcha')
const OrgDaily = lazyNamed(() => import('./TenantDaily'), 'OrgDaily')
const SecurityPanel = lazyNamed(() => import('./AdminSecurityPanel'), 'AdminSecurityPanel')
const ProvidersSection = lazyNamed(() => import('./ProvidersSection'), 'ProvidersSection')
const PlansPanel = lazyNamed(() => import('./PlansPanel'), 'PlansPanel')
const AuditSection = lazyNamed(() => import('./AuditSection'), 'AuditSection')
const OrgDomains = lazyNamed(() => import('./OrgDomains'), 'OrgDomains')
const SiteDomains = lazyNamed(() => import('./SiteDomains'), 'SiteDomains')
const RolesPanel = lazyNamed(() => import('./roles/RolesPanel'), 'RolesPanel')

export interface NavTab {
  key: string
  label: string
  // Only an administrator of the whole server sees it.
  siteOnly?: boolean
  // Only in an organisation's console (a tenant's own, or a site administrator in a tenant's scope).
  orgOnly?: boolean
  render: () => ReactNode
}
// The labels the sidebar puts over its sections. Home has none: it stands first, outside every group.
export type NavGroup = 'people' | 'content' | 'settings' | 'oversight'
export const NAV_GROUPS: readonly { key: NavGroup; label: string }[] = [
  { key: 'people', label: tc.groups.people },
  { key: 'content', label: tc.groups.content },
  { key: 'settings', label: tc.groups.settings },
  { key: 'oversight', label: tc.groups.oversight },
]

// The keys that open the home: the route's own (internal/api/routes.go, GET /api/admin/dashboard): any one of them. Each
// block of it then asks for the key of its own list. No site key is one: the site's blocks are shown in the site's
// console only, whose administrators hold these keys too, so a role of site keys alone would open an empty home.
export const HOME_KEYS: readonly PermissionKey[] = [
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

export interface NavSection {
  key: AdminSection
  label: string
  Icon: typeof Users
  // The group the sidebar lists it under; none for the home.
  group?: NavGroup
  siteOnly?: boolean
  // Only in an organisation's console (the console shows it only where roles are on and the person may read them).
  orgOnly?: boolean
  tabs: NavTab[]
}

const later = (node: ReactNode) => <Suspense fallback={<PageFallback />}>{node}</Suspense>

// The sidebar's items, each with the pages along its top. What only the server's own administrators may open is marked
// (a tenant's administrator gets the rest, for their tenant).
export const NAV: readonly NavSection[] = [
  {
    key: 'home',
    label: tc.sections.home,
    Icon: LayoutDashboard,
    tabs: [{ key: 'home', label: tc.sections.home, render: () => <HomePanel /> }],
  },
  {
    key: 'users',
    label: tc.sections.users,
    group: 'people',
    Icon: Users,
    tabs: [
      { key: 'all', label: tc.tabs.users.all, render: () => <UsersList /> },
      { key: 'invites', label: tc.tabs.users.invites, render: () => <InvitesPanel /> },
      // A deleted person's item is their account's, which an organisation's console never acts on (3.7).
      { key: 'deleted', label: tc.tabs.users.deleted, siteOnly: true, render: () => later(<DeletedPeople />) },
    ],
  },
  {
    key: 'groups',
    label: tc.sections.groups,
    group: 'people',
    Icon: UsersRound,
    tabs: [{ key: 'groups', label: tc.sections.groups, render: () => <GroupsPanel /> }],
  },
  {
    key: 'roles',
    label: tc.sections.roles,
    group: 'people',
    Icon: BadgeCheck,
    orgOnly: true,
    tabs: [{ key: 'roles', label: tc.sections.roles, render: () => later(<RolesPanel />) }],
  },
  {
    key: 'tenants',
    label: tc.sections.tenants,
    group: 'people',
    Icon: Building2,
    siteOnly: true,
    tabs: [
      { key: 'tenants', label: tc.tabs.tenants.tenants, render: () => <TenantsPanel /> },
      { key: 'plans', label: tc.tabs.tenants.plans, render: () => later(<PlansPanel />) },
      { key: 'domains', label: tdom.site.title, render: () => later(<SiteDomains />) },
    ],
  },
  {
    key: 'spaces',
    label: tc.sections.spaces,
    group: 'content',
    Icon: LayoutGrid,
    tabs: [
      { key: 'all', label: tc.tabs.spaces.all, render: () => <SpacesPanel /> },
      { key: 'deleted', label: tc.tabs.spaces.deleted, render: () => later(<DeletedSpaces />) },
    ],
  },
  {
    key: 'storage',
    label: tc.sections.storage,
    group: 'content',
    Icon: Database,
    tabs: [
      { key: 'manage', label: tc.tabs.storage.manage, render: () => later(<ManagePanel />) },
      { key: 'usage', label: tc.tabs.storage.usage, render: () => <UsagePanel /> },
      { key: 'rules', label: tc.tabs.storage.rules, siteOnly: true, render: () => later(<StorageRules />) },
      {
        key: 'connections',
        label: tc.tabs.storage.connections,
        siteOnly: true,
        render: () => later(<ConnectionsSection />),
      },
      { key: 'github', label: tc.tabs.storage.github, orgOnly: true, render: () => later(<OrgGitHub />) },
      { key: 'target', label: tc.tabs.storage.target, orgOnly: true, render: () => later(<OrgStorageTarget />) },
    ],
  },
  {
    key: 'settings',
    label: tc.sections.settings,
    group: 'settings',
    Icon: Layers,
    tabs: [
      { key: 'settings', label: tc.sections.settings, render: () => <SettingsPanel /> },
      // The organisation's sign-in: its own SSO (3.6 d3) and email domains (d2); a site administrator has them on each
      // tenant's page.
      { key: 'signin', label: tdom.signinTab, orgOnly: true, render: () => later(<OrgDomains />) },
      // Its own mail server (3.6) and whether it may borrow the site's.
      { key: 'mail', label: tm.org.tab, orgOnly: true, render: () => later(<OrgMail />) },
      // Its own captcha provider (3.6).
      { key: 'captcha', label: tm.orgCaptcha.tab, orgOnly: true, render: () => later(<OrgCaptcha />) },
      // Its own daily text interfaces (3.6) and whether it may borrow the site's.
      { key: 'daily', label: tm.orgDaily.tab, orgOnly: true, render: () => later(<OrgDaily />) },
    ],
  },
  {
    key: 'security',
    label: tc.sections.security,
    group: 'settings',
    Icon: Shield,
    siteOnly: true,
    tabs: [
      { key: 'signin', label: tc.tabs.security.signin, render: () => later(<SecurityPanel />) },
      { key: 'providers', label: tc.tabs.security.providers, render: () => later(<ProvidersSection />) },
      { key: 'access', label: tc.tabs.security.access, render: () => later(<AccessPanel />) },
    ],
  },
  {
    key: 'mail',
    label: tc.sections.mail,
    group: 'settings',
    Icon: Mail,
    siteOnly: true,
    tabs: [{ key: 'mail', label: tc.sections.mail, render: () => later(<MailPanel />) }],
  },
  {
    key: 'daily',
    label: tc.sections.daily,
    group: 'settings',
    Icon: Quote,
    siteOnly: true,
    tabs: [{ key: 'daily', label: tc.sections.daily, render: () => later(<DailyPanel />) }],
  },
  {
    key: 'audit',
    label: tc.sections.audit,
    group: 'oversight',
    Icon: FileText,
    tabs: [{ key: 'audit', label: tc.sections.audit, render: () => later(<AuditSection />) }],
  },
  {
    key: 'status',
    label: tc.sections.status,
    group: 'oversight',
    Icon: Activity,
    siteOnly: true,
    tabs: [{ key: 'status', label: tc.sections.status, render: () => <StatusPanel /> }],
  },
]

// What an emergency proof opens (docs/api.md, "Emergency accounts"): the organisation's members and invitations, its
// settings and its sign-in (providers and domains), and its audit log. Everything else of the console reads spaces,
// people, storage or content, which the proof does not reach; the server refuses it, and it is not offered.
const EMERGENCY_TABS: Record<string, readonly string[]> = {
  users: ['all', 'invites'],
  settings: ['settings', 'signin'],
  audit: ['audit'],
}
export function emergencyNav(sections: NavSection[]): NavSection[] {
  return sections
    .filter((s) => s.key in EMERGENCY_TABS)
    .map((s) => ({ ...s, tabs: s.tabs.filter((t) => EMERGENCY_TABS[s.key]!.includes(t.key)) }))
}

// What this administrator may open. `org`: the console is an organisation's (not the site's, nor the default tenant's,
// which is no organisation).
export function navFor(site: boolean, org = !site): NavSection[] {
  return NAV.filter((s) => (site || !s.siteOnly) && (org || !s.orgOnly)).map((s) => ({
    ...s,
    tabs: s.tabs.filter((t) => (site || !t.siteOnly) && (org || !t.orgOnly)),
  }))
}
