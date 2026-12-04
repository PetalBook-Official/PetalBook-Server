import type { OrgsMessages } from '../orgsTypes.ts'

export const orgsEn: OrgsMessages = {
  scoped: {
    region: 'A sign-in for one organization only',
    notice: (org: string) => `This sign-in is for ${org} only.`,
    more: 'To use the rest of your account, sign in with your own password or passkey.',
    signInFully: 'Sign in fully',
  },
  title: 'Organizations',
  intro:
    'Your account is yours. Joining or leaving an organization changes your place in it, and nothing about your account.',
  mine: 'Organizations you are in',
  none: 'You are not in any organization yet.',
  suspended: 'Suspended',
  leave: 'Leave',
  joinHeading: 'Organizations you can join',
  joinHelp: 'These organizations know the domain of an email address you have verified.',
  joinNone: 'There is no organization to join.',
  via: {
    auto: 'Join directly with that address',
    request: 'Ask to join: an administrator decides',
    sso: 'Join by signing in through its single sign-on',
  },
  joinNow: 'Join',
  ask: 'Ask to join',
  asked: (expires: string) => `Your request is waiting for an administrator, until ${expires}.`,
  withdraw: 'Withdraw the request',
  joined: (name: string) => `You joined ${name}.`,
  requested: (name: string) => `Your request to join ${name} was sent.`,
  withdrawn: 'The request was withdrawn.',
  joinFailed: 'Could not join.',
  createHeading: 'Make an organization of your own',
  createHelp: 'You become its administrator.',
  name: 'Name of the organization',
  slug: 'Address',
  slugHelp: '2 to 32 characters: lower-case letters, digits and hyphens.',
  create: 'Make the organization',
  created: (name: string) => `${name} was made.`,
  createFailed: 'Could not make the organization.',
  leaveTitle: (name: string) => `Leave ${name}?`,
  leaveHelp:
    'Your places in its spaces and groups, and the tokens and grants bound to it, end. Your account, and everything of yours outside it, stays as it is.',
  removeTitle: (name: string) => `Remove ${name} from this organization?`,
  removeHelp:
    'Their places in its spaces and groups, and the tokens and grants bound to it, end. Their account, and everything of theirs outside it, stays.',
  planFailed: 'Could not read what would happen.',
  recycle: 'Spaces nobody else is in go to the organization’s recycle bin',
  recycleDays: (n: number) => `Kept for ${n} days, and can be restored meanwhile.`,
  transfer: 'Spaces handed on',
  transferTo: (to: string, why: string) => `to ${to} (${why})`,
  whys: { named: 'named', editor: 'the earliest editor', heir: 'the heir' },
  leaves: 'Spaces left',
  revoke: (tokens: number, grants: number, groups: number) =>
    `${tokens} tokens, ${grants} grants and ${groups} group memberships end.`,
  onlyWayIn: (org: string) =>
    `${org}'s single sign-on is the only way you sign in. Once you leave it no longer signs you in: set a password or a passkey in Settings, Security first.`,
  // The spaces nobody else owns, with other people in them: each needs a new owner, chosen before the person goes.
  needsHeir: (leaving: boolean, n: number) =>
    leaving
      ? `You are the only owner of ${n === 1 ? 'a space' : `${n} spaces`} that other people are in. Choose who takes ${n === 1 ? 'it' : 'each'} over before you leave:`
      : `They are the only owner of ${n === 1 ? 'a space' : `${n} spaces`} that other people are in. Choose who takes ${n === 1 ? 'it' : 'each'} over before you remove them:`,
  heirFor: (space: string) => `Who takes over ${space}`,
  heirSearch: 'Search by name or username',
  heirChoose: 'Choose a person',
  heirNone: 'Nobody found.',
  blockers: {
    last_admin: 'An organization keeps at least one administrator: make someone else one first.',
    last_emergency_account: 'This organization requires single sign-on: keep at least one emergency account.',
  },
  confirmLeave: 'Leave',
  confirmRemove: 'Remove',
  working: 'Working…',
  cancel: 'Cancel',
  left: (name: string) => `You left ${name}.`,
  takenOut: (name: string) => `${name} was removed from this organization.`,
  accept: {
    heading: (org: string) => `Join ${org}`,
    asYou: (username: string) => `You join as ${username}.`,
    button: (org: string) => `Join ${org}`,
    joining: 'Joining…',
    done: (org: string) => `You joined ${org}.`,
    open: 'Open the app',
    signInFirst: 'This invitation was sent to an address that has an account: sign in to that account to accept it.',
    signIn: 'Sign in',
    other: 'Use another account',
  },
}
