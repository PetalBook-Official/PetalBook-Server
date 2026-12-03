import type { NotifyMessages } from '../notifyTypes.ts'

export const notifyEn: NotifyMessages = {
  bell: {
    label: 'Notifications',
    unread: (n: number) => (n >= 100 ? 'Notifications, more than 99 unread' : `Notifications, ${n} unread`),
    count: (n: number) => (n >= 100 ? '99+' : String(n)),
  },
  title: 'Notifications',
  markAll: 'Mark all as read',
  viewAll: 'See all notifications →',
  back: 'Back',
  empty: 'No new notifications',
  emptyHelp: 'You will hear about it here when a space has problems, someone adds you to a space, or a sync breaks.',
  emptyUnread: 'Nothing unread',
  emptyKind: 'No notifications of this kind yet',
  loadFailed: 'Could not read the notifications.',
  retry: 'Try again',
  more: 'Show earlier',
  loading: 'Loading…',
  filterLabel: 'Filter by type',
  filters: {
    all: 'All',
    unread: 'Unread',
    problems: 'Problems',
    invite: 'Invitations',
    mention: 'Mentions',
    sync: 'Sync',
    todo: 'Reminders',
    space_taken_over: 'Space takeovers',
    space_transferred: 'Space transfers',
    space_refetched: 'Spaces fetched again',
    account_changed: 'Account changes',
    password_set: 'Password',
    email_released: 'Email address',
    viewed_as: 'Viewed as you',
    link_reauth: 'Linked accounts',
    domain_lapsed: 'Email domains',
    join_requested: 'Requests to join',
    emergency_signin: 'Emergency access',
    emergency_unready: 'Emergency account not ready',
    emergency_action: 'Emergency access changes',
    join_approved: 'Joined',
  },
  unreadMark: 'Unread',
  moreProblems: (n: number) => (n === 1 ? 'And 1 more space has problems.' : `And ${n} more spaces have problems.`),
  ongoing: 'Still open',
  markRead: 'Mark as read',
  historyHelp: 'Earlier notifications are here. Read ones are kept for 30 days, and every one for six months at most.',
  items: {
    unknown: 'A notification',
    problems: {
      title: (space: string, n: number) => (n === 1 ? `“${space}” has 1 problem` : `“${space}” has ${n} problems`),
      body: (what: string) => `${what}. Open it to fix.`,
      kinds: {
        no_id: (n: number) => (n === 1 ? '1 file has no id' : `${n} files have no id`),
        duplicate_id: (n: number) => (n === 1 ? '1 page shares its id' : `${n} pages share an id`),
        bad_header: (n: number) => (n === 1 ? '1 page has a broken header' : `${n} pages have a broken header`),
        type_mismatch: (n: number) => (n === 1 ? '1 field does not fit its type' : `${n} fields do not fit their type`),
        not_in_type: (n: number) => (n === 1 ? '1 field is not in the type' : `${n} fields are not in the type`),
        broken_link: (n: number) => (n === 1 ? '1 link is broken' : `${n} links are broken`),
        missing_asset: (n: number) => (n === 1 ? '1 attachment is missing' : `${n} attachments are missing`),
        duplicate_title: (n: number) => (n === 1 ? '1 title is repeated' : `${n} titles are repeated`),
      },
      join: ', ',
    },
    invite: {
      title: (by: string, space: string) => `${by} added you to “${space}”`,
      titleNoName: (space: string) => `You were added to “${space}”`,
      body: (role: string) => `You are ${role} there. Open it to go in.`,
      roles: { owner: 'an owner', editor: 'an editor', viewer: 'a viewer' },
    },
    sync: {
      failedTitle: (space: string) => `The sync of “${space}” has a problem`,
      okTitle: (space: string) => `The sync of “${space}” works again`,
      okBody: 'The connection is back, and the changes that piled up will be pushed.',
      failedBody: {
        auth: 'The remote does not accept the current authorisation: connect again.',
        hostkey: "The remote server's host key changed: it needs you to confirm.",
        clone: 'The remote repository cannot be opened: check the address and the permissions.',
        rewritten: "The remote's history was rewritten: you decide whether to accept it or keep yours.",
        connection_expired: 'The GitHub authorisation ran out: connect again.',
        connection_missing: 'The connection the sync used is gone: choose another one.',
        fallback: 'Something went wrong reaching the remote. Open it for details.',
      },
    },
    mention: { title: 'Someone mentioned you', body: 'Open it to see.' },
    todo: { title: 'A reminder', body: 'Open it to see.' },
    accountChanged: {
      title: (by: string) => (by ? `${by} changed your account` : 'Your account was changed'),
      body: (fields: string) => `What changed: ${fields}. Open your profile to see it.`,
      fields: { name: 'name', username: 'username', email: 'email address', emailVerified: 'email verification' },
      join: ', ',
    },
    passwordSet: {
      title: (by: string) => (by ? `${by} set a temporary password for you` : 'A temporary password was set for you'),
      body: 'You were signed out everywhere. Sign in with it, then choose a password of your own.',
    },
    emailReleased: {
      title: (email: string) => `Your email address “${email}” moved to another account`,
      body: 'It was not verified, and someone proved it is theirs. Set an address of your own in your profile.',
    },
    linkReauth: {
      title: (name: string) => `Connect your ${name} account again`,
      body: (login: string) =>
        login
          ? `${login} could not be renewed: the access was revoked or has ended. Spaces that sync through it wait until you connect again.`
          : 'The access was revoked or has ended. Spaces that sync through it wait until you connect again.',
    },
    domainLapsed: {
      title: (domain: string) => `${domain} is no longer verified`,
      body: (since: string) =>
        since
          ? `Its DNS record has been missing since ${since}, so the claim lapsed. Publish the record again with a new code and check it.`
          : 'Its DNS record went missing for 7 days, so the claim lapsed. Publish the record again with a new code and check it.',
    },
    emergencySignin: {
      title: (name: string) => `${name} entered with an emergency account`,
      body: (until: string) =>
        `Single sign-on was bypassed: the entry reaches the organization's administration only, until ${until}. Review its members and settings if this was not agreed.`,
    },
    emergencyUnready: {
      title: (name: string) => `${name} is no longer a usable emergency account`,
      body: 'They were the only emergency account that could be used, and the organization requires single sign-on: if the identity provider fails, nobody can get in. Name another emergency account, or ask them to add a passkey again.',
    },
    emergencyAction: {
      title: (name: string) => `${name} changed sign-in with emergency access`,
      body: (what: string) =>
        `${what}. Emergency access is limited to one hour and to administration only while single sign-on is required; this ends that limit. Review the sign-in settings if this was not agreed.`,
      what: {
        sso_only_off: 'Single sign-on only was turned off',
        provider_disabled: 'A sign-in provider was disabled',
        provider_deleted: 'A sign-in provider was deleted',
        sign_in_off: 'A change left single sign-on unable to sign anyone in',
      } as Record<string, string>,
    },
    joinRequested: {
      title: (name: string) => `${name} asks to join`,
      body: (domain: string) =>
        `They signed up with an address on ${domain}. Approve or deny the request in the organization's sign-in settings.`,
    },
    joinApproved: {
      title: (tenant: string) => `Welcome to ${tenant}`,
      body: (by: string) => (by ? `${by} approved your request to join.` : 'Your request to join was approved.'),
      byDomain: (domain: string) => `Your verified address on ${domain} joined you to it.`,
    },
    viewedAs: {
      title: (by: string) => (by ? `${by} viewed the app as you` : 'An administrator viewed the app as you'),
      body: (reason: string) =>
        reason ? `Read only: nothing was changed. Reason: ${reason}` : 'Read only: nothing was changed.',
    },
    takeover: {
      takenTitle: (by: string, space: string) => `${by} took over “${space}”`,
      transferredTitle: (by: string, space: string) => `${by} transferred “${space}”`,
      body: (reason: string) =>
        reason ? `You are an editor of it now. Reason: ${reason}` : 'You are an editor of it now.',
    },
    refetched: {
      title: (space: string) => `“${space}” was fetched again from its remote repository`,
      nothing:
        'Its repository on the server had been lost. The space is back as the remote has it, and nothing was left to set aside.',
      lost: 'Its repository on the server had been lost. The space is back as the remote has it.',
      unkept: (n: number) =>
        ` ${n} ${n === 1 ? 'entry' : 'entries'} of what was left could not be read and ${n === 1 ? 'stays' : 'stay'} in a folder on the server. Ask an administrator to look at ${n === 1 ? 'it' : 'them'}.`,
      kept: (files: number) =>
        `Its repository on the server had been lost. The space is back as the remote has it. ${files} ${files === 1 ? 'file' : 'files'} found in what was left are kept on the server only, were not pushed, and are not in the space. Ask an administrator to look at them.`,
    },
  },
  browser: {
    heading: 'Browser notifications',
    help: 'While a tab of PetalBook is open, your browser shows a notice when a new notification comes. Nothing is shown when no tab is open (that needs a push service, which comes later).',
    switch: 'Show notifications in this browser',
    on: 'On',
    off: 'Off',
    denied:
      'The browser refused notifications. Allow them in the site settings next to the address bar, then come back and switch this on.',
    unsupported: 'This browser does not support web notifications.',
    insecure: 'Web notifications only work on https or localhost.',
    pre: {
      title: 'Turn on browser notifications?',
      body: 'After you press Continue, the browser asks whether PetalBook may show notifications. It only applies to this browser, and you can switch it off here at any time.',
      continue: 'Continue',
      cancel: 'Not now',
    },
    granted: 'Browser notifications are on',
    count: (n: number) => (n === 1 ? 'You have 1 new notification' : `You have ${n} new notifications`),
    details: 'Show what the notification is about',
    detailsHelp: 'Off: a notice only says how many came, so names of spaces and people are not shown on the screen.',
  },
}
