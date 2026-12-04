import type { NotificationItem } from '@/api/types'
import { settingsPath } from '@/components/settings/sections'
import { absoluteTime } from '@/lib/time'
import { adminPath, spaceUrls } from '@/lib/urls'
import { tn } from '@/i18n/notify'

// The sentence of a notification and where it leads, from the kind and the facts the server stored. A kind this client
// does not know (a newer server) is a plain notice that leads nowhere.

export interface Described {
  title: string
  body: string
  // Where clicking goes ('' for nowhere), and the space that settings address then (the one the notice is about).
  to: string
  space?: string
}

const str = (v: unknown, fallback = ''): string => (typeof v === 'string' ? v : fallback)
const num = (v: unknown): number => (typeof v === 'number' && Number.isFinite(v) ? v : 0)

// The kinds of problem in the order the check page lists them.
const PROBLEM_ORDER = [
  'no_id',
  'duplicate_id',
  'bad_header',
  'type_mismatch',
  'not_in_type',
  'broken_link',
  'missing_asset',
  'duplicate_title',
] as const

export function describeNotification(n: NotificationItem): Described {
  const p = n.payload
  const p2 = tn.items
  switch (n.kind) {
    case 'problems': {
      const counts = (p.counts ?? {}) as Record<string, unknown>
      const what = PROBLEM_ORDER.filter((k) => num(counts[k]) > 0).map((k) => p2.problems.kinds[k](num(counts[k])))
      return {
        title: p2.problems.title(str(p.space), num(p.total)),
        body: p2.problems.body(what.join(p2.problems.join)),
        to: spaceUrls(n.ref).check(),
      }
    }
    case 'invite': {
      const space = str(p.space)
      const by = str(p.by)
      const roles = p2.invite.roles as Record<string, string>
      return {
        title: by ? p2.invite.title(by, space) : p2.invite.titleNoName(space),
        body: p2.invite.body(roles[str(p.role)] ?? str(p.role)),
        to: spaceUrls(n.ref).home(),
      }
    }
    case 'sync': {
      const space = str(p.space)
      if (p.event === 'ok')
        return { title: p2.sync.okTitle(space), body: p2.sync.okBody, to: settingsPath('sync'), space: n.ref }
      const bodies = p2.sync.failedBody as Record<string, string>
      const key = str(p.state) === 'rewritten' ? 'rewritten' : str(p.kind)
      return {
        title: p2.sync.failedTitle(space),
        body: bodies[key] ?? bodies.fallback,
        to: settingsPath('sync'),
        space: n.ref,
      }
    }
    // Someone proved an address the person held unverified (3.6).
    case 'email_released':
      return { title: p2.emailReleased.title(str(p.email)), body: p2.emailReleased.body, to: settingsPath('profile') }
    // A linked account's tokens could not be renewed: the person connects it again.
    case 'link_reauth':
      return {
        title: p2.linkReauth.title(str(p.name, str(p.provider))),
        body: p2.linkReauth.body(str(p.login)),
        to: settingsPath('connections'),
      }
    // An email domain the person's organisation had verified lapsed: its record was missing for 7 days.
    case 'domain_lapsed':
      return {
        title: p2.domainLapsed.title(str(p.domain, n.ref)),
        body: p2.domainLapsed.body(str(p.missingSince) ? absoluteTime(str(p.missingSince)) : ''),
        to: adminPath('settings', 'signin'),
      }
    // One of the organisation's emergency accounts entered it by its password and a passkey (3.7): to its other administrators.
    case 'emergency_signin':
      return {
        title: p2.emergencySignin.title(str(p.name, str(p.username))),
        body: p2.emergencySignin.body(str(p.until) ? absoluteTime(str(p.until)) : ''),
        to: adminPath('audit'),
      }
    // The organisation's only ready emergency account can no longer be used (3.7): to its other administrators.
    case 'emergency_unready':
      return {
        title: p2.emergencyUnready.title(str(p.name, str(p.username))),
        body: p2.emergencyUnready.body,
        to: adminPath('users'),
      }
    // Under emergency access, single sign-on was turned off or a sign-in provider disabled or deleted (3.7).
    case 'emergency_action':
      return {
        title: p2.emergencyAction.title(str(p.name, str(p.username))),
        body: p2.emergencyAction.body(p2.emergencyAction.what[str(p.action)] ?? str(p.action)),
        to: adminPath('settings', 'signin'),
      }
    // Someone with an address on a verified domain asked to join the organisation (3.6 d5): to its administrators.
    case 'join_requested':
      return {
        title: p2.joinRequested.title(str(p.name, str(p.username))),
        body: p2.joinRequested.body(str(p.domain)),
        to: adminPath('settings', 'signin'),
      }
    // The person's request to join was approved, which made this account.
    case 'join_approved':
      return {
        title: p2.joinApproved.title(str(p.tenant)),
        body: p.domain ? p2.joinApproved.byDomain(str(p.domain)) : p2.joinApproved.body(str(p.by)),
        to: '',
      }
    // An administrator viewed the app as the person (made only once the owner decides the person is told).
    case 'viewed_as':
      return { title: p2.viewedAs.title(str(p.by)), body: p2.viewedAs.body(str(p.reason)), to: '' }
    // An administrator took over or transferred a space the person owned.
    case 'space_taken_over':
    case 'space_transferred': {
      const title = n.kind === 'space_taken_over' ? p2.takeover.takenTitle : p2.takeover.transferredTitle
      return {
        title: title(str(p.by), str(p.space)),
        body: p2.takeover.body(str(p.reason)),
        to: spaceUrls(n.ref).home(),
      }
    }
    // The server's copy of a space lost its repository and was fetched again from the remote.
    case 'space_refetched': {
      const files = num(p.files)
      return {
        title: p2.refetched.title(str(p.space)),
        // What could not be kept is said too: it stays in a folder on the server and is in neither place.
        body:
          (files > 0 ? p2.refetched.kept(files) : num(p.unkept) > 0 ? p2.refetched.lost : p2.refetched.nothing) +
          (num(p.unkept) > 0 ? p2.refetched.unkept(num(p.unkept)) : ''),
        to: spaceUrls(n.ref).home(),
      }
    }
    // Someone else changed the person's name, username or address: the fields, never the values.
    case 'account_changed': {
      const names = p2.accountChanged.fields as Record<string, string>
      const fields = (Array.isArray(p.fields) ? p.fields : []).map((f) => names[str(f)] ?? str(f)).filter(Boolean)
      return {
        title: p2.accountChanged.title(str(p.by)),
        body: p2.accountChanged.body(fields.join(p2.accountChanged.join)),
        to: settingsPath('profile'),
      }
    }
    // An administrator gave the person a temporary password.
    case 'password_set':
      return { title: p2.passwordSet.title(str(p.by)), body: p2.passwordSet.body, to: settingsPath('profile') }
    case 'mention':
    case 'todo':
      return { title: p2[n.kind].title, body: p2[n.kind].body, to: n.ref ? spaceUrls(n.ref).home() : '' }
    default:
      return { title: p2.unknown, body: '', to: '' }
  }
}
