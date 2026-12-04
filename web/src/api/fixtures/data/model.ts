// What a fixture server holds: plain typed records, declared here and filled by `createData`. Nothing in this file
// decides anything; the routes read and write these arrays.

import type {
  JoinableOrg,
  JoinStatus,
  RegistrationMode,
  CaptchaProvider,
  ConsentInfo,
  DiscoveredSSO,
  EndedReason,
  FolderBinding,
  Favorite,
  PageMeta,
  PageType,
  PageTemplate,
  Problem,
  Permission,
  SpaceRole,
  SavedView,
  SettingsNotice,
  SpaceInfo,
  TemplateDefaults,
  TenantVerify,
} from '../../types.ts'
import { createAdminData, type AdminData } from './admin.ts'
import { createArea, type AreaData } from './area.ts'
import { DEMO_EMPTY_FOLDERS, DEMO_NAME, DEMO_PAGES, DEMO_TAG_COLORS } from './demo.ts'
import { DEMO_SINGLE_USER, DEMO_ADMIN, SETUP_TOKEN, type UserRec } from './people.ts'
import type { ReverifyRec } from '../routes/reverify.ts'

export interface StoredPage {
  id: string
  folder: string
  // The file's name in its folder, made from the title when the page is written.
  file: string
  meta: PageMeta
  body: string
  // Milliseconds; the answer says it as RFC 3339.
  updated: number
}

export interface DraftRec {
  version: string
  baseRev: string
  meta: PageMeta
  body: string
  updated: number
  // When the draft was first stored on this base.
  first: number
}

export interface SpaceData {
  info: SpaceInfo
  // The tenant the space is in; absent: the personal home (the default tenant).
  tenant?: string
  pages: StoredPage[]
  folders: string[]
  types: PageType[]
  bindings: FolderBinding[]
  templates: PageTemplate[]
  defaults: TemplateDefaults
  // The saved views of a folder or a tag, by scope (`folder=Work`).
  views: Record<string, { rev: string; views: SavedView[] }>
  favorites: Favorite[]
  tagColors: Record<string, string>
  folderStyles: Record<string, { icon: string; color: string }>
  // The ids of the pages pinned in a folder, in order, by folder.
  pins: Record<string, string[]>
  sourcePresets: string[] | null
  // What the server did about a settings file it could not use; only those who manage the space are told.
  settingsNotices: SettingsNotice[]
  // One signed-in person, so one draft per page.
  drafts: Record<string, DraftRec>
  // The draft the server applied on its own (the sweeper), by page: its version and the rev the file got. Kept until a
  // draft is stored or deleted again; read only while the file is still at that rev.
  swept: Record<string, { version: string; rev: string }>
  // What the server found wrong in the space (the check page lists them).
  checks: Problem[]
}

export interface ProviderRec {
  slug: string
  kind: 'oidc' | 'saml' | 'github' | 'oauth2'
  name: string
  icon?: string
  order?: number
  [extra: string]: unknown
}

export interface AuthData {
  mode: 'single' | 'accounts'
  // No account exists: the first-run page.
  setup: boolean
  setupToken: string
  users: UserRec[]
  // Who is signed in (a user id), or nobody.
  signedIn: string | null
  hold: 'passkey' | 'password' | null
  // The organization the session is for alone (a sign-in through its single sign-on by the domain rule).
  scoped?: string
  ended?: EndedReason
  providers: ProviderRec[]
  loginMode: 'dual' | 'sso_first' | 'sso_redirect' | 'local_only'
  passkeys: boolean
  // Password sign-up is offered (the registration mode is open and mail is on).
  register: boolean
  // The registration mode of the page's tenant: what a person who cannot sign up is told.
  registerMode: RegistrationMode
  forgot: boolean
  orgCreation: boolean
  // The organizations the person may join by a verified address of theirs (3.7), with how and their pending request.
  joinable: JoinableOrg[]
  // Some verified domain joins people to its organisation at sign-up (3.6 d5), by mode: an address there
  // registers in it even while `register` is false.
  joinDomains: Record<string, { mode: 'auto' | 'request'; tenant: { slug: string; name: string } }>
  // The requests to join that sign-ups became, by the registration link's token (the waiting page).
  joinWaiting: Record<string, JoinStatus>
  // The page the registration form links to for the terms.
  termsUrl?: string
  // The invite that exists from the start.
  invite: {
    token: string
    // The organization the invitation is for: a person who is signed in accepts it as themself.
    tenant?: { id: string; slug: string; name: string }
    role: 'member' | 'viewer' | 'admin'
    fill?: { username: string; name: string; email: string }
  } | null
  // The challenge a captcha request answers with, or none.
  captcha: { provider?: CaptchaProvider; siteKey?: string; id?: string; image?: string } | null
  // Verified domains routed to a single sign-on (3.6 d4), by domain (lower case): what POST /api/auth/discover answers.
  ssoDomains: Record<string, DiscoveredSSO>
  // OAuth authorization requests waiting for the person's consent, by `req`. The places a grant may be bound to and the
  // tenant of each space are the person's (data/places), not part of the request.
  consents: Record<string, ConsentRec>
  // The organization the session last chose (PUT /api/session/tenant); absent: none.
  currentTenant?: string
  // What an organization asks of the session before it is entered, by tenant id (docs/api.md, "Security rules per
  // organisation"): the session says it of the membership, every request into the organization answers its code,
  // and a verification (its single sign-on, a passkey) lifts it. Absent: nothing is asked.
  gates?: Record<string, TenantVerify>
  // The organization a passkey ceremony was begun for (POST /api/session/verify/passkey/begin).
  verifying?: string
  // The organization an emergency entry was begun for (POST /api/session/emergency/begin).
  emergencyFor?: string
  // The step-up of high-risk actions (routes/reverify.ts). Absent: the session is always fresh.
  reverify?: ReverifyRec
}

export type ConsentRec = Omit<ConsentInfo, 'tenants' | 'tenant' | 'spaces'> & {
  spaces: Omit<ConsentInfo['spaces'][number], 'tenant'>[]
}

// The site's feature switches, as GET /api/settings says them.
export const DEFAULT_FEATURES: Record<string, boolean> = {
  'accounts.multipleEmails': false,
  'features.adminView': false,
  'features.auditDownload': false,
  'features.customRoles': false,
  'features.tenantAudit': true,
  'features.domains': false,
  'features.githubConnect': true,
  'features.idpAdmins': false,
  'features.mcp': false,
  'features.orgCreation': false,
  'features.ownCaptcha': false,
  'features.ownConnections': false,
  'features.ownDaily': false,
  'features.ownSso': false,
  'features.passkeys': true,
  'features.tenancy': false,
  'features.tokens': true,
  'mail.ownSender': false,
}

export interface FixtureData {
  auth: AuthData
  features: Record<string, boolean>
  // What the administration console reads (data/admin.ts).
  admin: AdminData
  spaces: SpaceData[]
  // The person's account, the people and groups around it, and what the settings pages read.
  area: AreaData
  // Counters for ids and versions, so a run is repeatable.
  counter: number
  // What a route appended: mail a person would be sent, and the like.
  sent: { mail: { to: string; kind: string; token?: string; code?: string }[] }
}

export interface FixtureOptions {
  now?: () => number
  mode?: 'single' | 'accounts'
  // No demo pages.
  empty?: boolean
  // The folder quick notes go to.
  inbox?: string
  // Accounts mode: nobody is signed in until a login.
  signedIn?: boolean
  // Accounts mode with no account: the first-run page.
  setup?: boolean
  providers?: ProviderRec[]
  loginMode?: AuthData['loginMode']
  passkeys?: boolean
  invite?: AuthData['invite']
  ssoDomains?: AuthData['ssoDomains']
  // Change what was built, before the server starts.
  data?: (d: FixtureData) => void
}

const ago = (now: number, minutes: number) => now - minutes * 60_000

export function emptySpace(info: Partial<SpaceInfo> & Pick<SpaceInfo, 'id' | 'name'>): SpaceData {
  return {
    info: {
      role: 'owner',
      permissions: ['read', 'write', 'members', 'manage'],
      personal: false,
      sync: 'local',
      inbox: 'Inbox',
      directRole: 'owner',
      viaGroups: false,
      disabled: false,
      ...info,
    },
    pages: [],
    folders: [''],
    types: [],
    bindings: [],
    templates: [],
    defaults: { folders: {}, quickNote: '' },
    views: {},
    favorites: [],
    tagColors: {},
    folderStyles: {},
    pins: {},
    sourcePresets: null,
    settingsNotices: [],
    drafts: {},
    swept: {},
    checks: [],
  }
}

const ROLE_PERMISSIONS: Record<SpaceRole, Permission[]> = {
  owner: ['read', 'write', 'members', 'manage'],
  editor: ['read', 'write'],
  viewer: ['read'],
}

// A space somebody else owns, which the signed-in person is a member of in `role`.
export function sharedSpace(data: FixtureData, role: SpaceRole, name = '团队'): SpaceData {
  const s = emptySpace({
    id: `01FSHARE${data.spaces.length}`,
    name,
    role,
    directRole: role,
    permissions: ROLE_PERMISSIONS[role],
  })
  data.spaces.push(s)
  return s
}

export function createData(options: FixtureOptions = {}): FixtureData {
  const now = (options.now ?? Date.now)()
  const accounts = options.mode === 'accounts'
  // A copy: the person's account is changed by the routes, and the demo people are shared.
  const user: UserRec = structuredClone(accounts ? DEMO_ADMIN : DEMO_SINGLE_USER)
  const space = emptySpace({
    id: 'default',
    name: DEMO_NAME,
    personal: accounts,
    inbox: options.inbox ?? 'Inbox',
  })
  if (!options.empty) {
    space.tagColors = { ...DEMO_TAG_COLORS }
    const taken = new Set<string>()
    for (const f of DEMO_EMPTY_FOLDERS) space.folders.push(f)
    DEMO_PAGES.forEach((p, i) => {
      const id = `01FX${(i + 1).toString(32).toUpperCase().padStart(6, '0')}`.replace(
        /[ILOU]/g,
        (c) => ({ I: 'W', L: 'X', O: 'Y', U: 'Z' })[c]!,
      )
      const meta: PageMeta = { id }
      if (p.title) meta.title = p.title
      if (p.subtitle) meta.subtitle = p.subtitle
      if (p.tags) meta.tags = [...p.tags]
      meta.created = p.created
      Object.assign(meta, p.extra)
      let file = `${p.title ?? `${p.created}-${id.slice(-4).toLowerCase()}`}.md`
      for (let n = 2; taken.has(`${p.folder}/${file}`); n++) file = `${p.title} ${n}.md`
      taken.add(`${p.folder}/${file}`)
      space.pages.push({ id, folder: p.folder, file, meta, body: p.body, updated: ago(now, p.ago) })
      for (let f = p.folder; f; f = f.includes('/') ? f.slice(0, f.lastIndexOf('/')) : '')
        if (!space.folders.includes(f)) space.folders.push(f)
    })
  }
  const data: FixtureData = {
    auth: {
      mode: options.mode ?? 'single',
      setup: options.setup ?? false,
      setupToken: SETUP_TOKEN,
      users: options.setup ? [] : [structuredClone(user)],
      signedIn: accounts ? (options.signedIn ? user.id : null) : user.id,
      hold: null,
      providers: options.providers ?? [],
      loginMode: options.loginMode ?? 'dual',
      passkeys: options.passkeys ?? true,
      register: false,
      registerMode: 'invite',
      forgot: false,
      orgCreation: false,
      joinable: [],
      joinDomains: {},
      joinWaiting: {},
      invite: options.invite ?? null,
      ssoDomains: options.ssoDomains ?? {},
      captcha: null,
      consents: {},
    },
    features: { ...DEFAULT_FEATURES },
    admin: createAdminData(now, user),
    spaces: [space],
    area: createArea(),
    counter: 0,
    sent: { mail: [] },
  }
  options.data?.(data)
  return data
}
