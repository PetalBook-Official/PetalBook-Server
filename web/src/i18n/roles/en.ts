import type { RolesMessages } from '../rolesTypes.ts'

export const rolesEn: RolesMessages = {
  nav: 'Roles',
  help: "Give people and groups more than the built-in administrator, member and viewer roles, and define roles for the organisation's spaces.",
  loadFailed: 'Could not load the roles',
  offHelp: 'This organisation does not have custom roles turned on.',
  orgTitle: 'Organisation roles',
  orgHelp:
    "A set of the organisation's permissions, given to members or groups. A role only adds; it never takes a permission away.",
  spaceTitle: 'Space roles',
  spaceHelp:
    "A set of a space's permissions, chosen for a member or a group of a space beside Owner, Editor and Viewer.",
  builtIn: 'Built in',
  builtInHelp: 'The built-in roles are fixed by the system and cannot be changed.',
  builtInHolds: (n: number) => (n === 1 ? '1 permission' : `${n} permissions`),
  builtInNothing: 'No extra organisation permissions',
  customHeading: 'Custom',
  none: 'No custom roles yet.',
  create: 'New role',
  createOrg: 'New organisation role',
  createSpace: 'New space role',
  open: 'Open',
  edit: 'Edit',
  delete: 'Delete',
  more: 'More actions',
  keysCount: (n: number) => (n === 1 ? '1 permission' : `${n} permissions`),
  heldBy: (people: number, groups: number) =>
    `${people} ${people === 1 ? 'person' : 'people'} · ${groups} ${groups === 1 ? 'group' : 'groups'}`,
  spaceHolders: (people: number, groups: number, spaces: number) =>
    `${people} ${people === 1 ? 'person' : 'people'} · ${groups} ${groups === 1 ? 'group' : 'groups'} · ${spaces} ${spaces === 1 ? 'space' : 'spaces'}`,
  readOnlyNote: 'You can read the roles. Making, changing, deleting and giving roles is for administrators.',
  limit: (n: number) => `At most ${n} roles of each level.`,

  editor: {
    createTitle: 'New organisation role',
    createSpaceTitle: 'New space role',
    editTitle: 'Edit role',
    viewTitle: 'Role',
    name: 'Name',
    nameHelp: (max: number) => `1 to ${max} characters, unique ignoring case.`,
    description: 'Description',
    descriptionHelp: (max: number) => `Up to ${max} characters; may be empty.`,
    nameRequired: 'Give the role a name',
    nameTooLong: (max: number) => `The name is at most ${max} characters`,
    descriptionTooLong: (max: number) => `The description is at most ${max} characters`,
    keys: 'Permissions',
    keysHelp: 'Tick what the role holds. None is fine: a role can be made first and filled later.',
    spaceKeysHelp: 'Reading is always included.',
    always: 'Always on',
    needs: (feature: string) => `Needs ${feature}, which this organisation does not have.`,
    selected: (n: number, total: number) => `${n} of ${total} selected`,
    save: 'Save',
    saving: 'Saving…',
    create: 'Create',
    creating: 'Creating…',
    cancel: 'Cancel',
    close: 'Close',
    created: (name: string) => `Made "${name}"`,
    saved: 'Saved',
    areas: {
      people: 'People',
      groups: 'Groups',
      spaces: 'Spaces',
      data: 'Data and audit',
      signin: 'Sign-in',
      settings: 'Settings and integrations',
      other: 'Other',
    },
  },

  errors: {
    failed: 'That did not work. Try again.',
    outranked:
      'That would give more than you hold yourself, or change someone who holds more than you do, so it is not allowed.',
    takeover: 'Only a member of the space can change the roles that manage it. Take the space over first.',
    notFound: 'That role is not there. It may have just been deleted.',
    featureOff: 'This organisation does not have custom roles turned on.',
  },

  holders: {
    title: 'Holders',
    help: 'The people and groups that hold this role directly. Everyone in a group holds it too.',
    people: 'People',
    groups: 'Groups',
    add: 'Add',
    addTitle: (name: string) => `Give "${name}" to…`,
    addHelp: "Search the organisation's members or groups and tick the ones to add.",
    searchPeople: 'Search members',
    searchGroups: 'Search groups',
    noPeople: 'Nobody holds this role directly.',
    noGroups: 'No group holds this role.',
    remove: 'Take back',
    removed: (who: string) => `Took it back from "${who}"`,
    added: (n: number) => `Added ${n}`,
    suspended: 'Suspended',
    shown: (n: number) => `Only the first ${n} are listed`,
    loadFailed: 'Could not load the holders',
    inSpace: (space: string) => `in "${space}"`,
    addSelected: (n: number) => `Add ${n}`,
    adding: 'Adding…',
    typeToSearch: 'Type a name to search.',
    noResult: 'Nothing found.',
    alreadyHolds: 'Holds it',
  },

  del: {
    title: (name: string) => `Delete the role "${name}"?`,
    help: (people: number, groups: number) =>
      people + groups === 0
        ? 'Nobody holds this role. It cannot be undone.'
        : `${people} ${people === 1 ? 'person' : 'people'} and ${groups} ${groups === 1 ? 'group' : 'groups'} hold this role and lose what it gives. It cannot be undone.`,
    spaceHelp: (people: number, groups: number, spaces: number) =>
      `${people} ${people === 1 ? 'member' : 'members'} and ${groups} ${groups === 1 ? 'group' : 'groups'} hold this role in ${spaces} ${spaces === 1 ? 'space' : 'spaces'}. Choose the role they get instead before deleting it.`,
    replaceLabel: 'Role they get instead',
    replaceViewer: 'Viewer',
    replaceEditor: 'Editor',
    replaceHelp: 'They move to this built-in role in the same step as the deletion.',
    confirm: 'Delete',
    deleting: 'Deleting…',
    cancel: 'Cancel',
    deleted: (name: string) => `Deleted "${name}"`,
  },

  subject: {
    title: 'Roles',
    personHelp: (name: string) =>
      `The organisation roles ${name} holds directly. Roles from a group are managed in the group.`,
    groupHelp: 'The organisation roles this group holds. Everyone in the group holds them.',
    none: 'No custom roles.',
    add: 'Add a role',
    addTitle: (name: string) => `Add a role to "${name}"`,
    pick: 'Choose a role',
    noneLeft: 'There is no role left to add.',
    remove: 'Take back',
    removed: (role: string) => `Took back "${role}"`,
    added: (role: string) => `Added "${role}"`,
    loadFailed: 'Could not load the roles',
    limit: (n: number) => `A person holds at most ${n} roles directly.`,
    openFor: (name: string) => `Roles of ${name}`,
    manage: 'Roles',
    close: 'Close',
    cancel: 'Cancel',
    confirm: 'Add',
    adding: 'Adding…',
    partial: 'The list reads the first 200 holders of each role; a role with more may not list this one.',
  },

  space: {
    custom: 'Custom',
    roleOf: (name: string) => `Role of ${name}`,
    builtInGroup: 'Built-in roles',
    customGroup: "The organisation's space roles",
    notAssignable: 'This role holds permissions you do not hold in this space',
    outranked:
      'That would give permissions you do not hold in this space, or change a member who holds more than you do, so it is not allowed.',
    takeover: 'Only a member of the space can change the roles that manage it. Take the space over first.',
    unknown: 'Custom role',
  },

  perm: {
    read: 'Read',
    write: 'Edit',
    members: 'Manage members',
    manage: 'Manage the space',
  },
  permHelp: {
    read: 'See pages, history, attachments and search',
    write: 'Create, change, move and delete pages and folders',
    members: 'Add, change and remove the members of the space',
    manage: 'Rename the space; its inbox, remote, sync, types and templates',
  },

  keyText: {
    'tenant.settings.read': 'Read the organisation and its settings',
    'tenant.settings.write': 'Change the organisation and its settings',
    'tenant.users.read': 'List people and read their accounts, memberships, sessions, identities and passkeys',
    'tenant.users.manage':
      "Change people's accounts, end their sessions, remove identities and passkeys, send password resets",
    'tenant.users.delete': 'Delete people',
    'tenant.invites.manage': 'Create, list and withdraw invitations',
    'tenant.groups.read': 'List groups, their members and their spaces',
    'tenant.groups.manage': 'Create, change and delete groups and their members',
    'tenant.spaces.create': 'Create spaces',
    'tenant.spaces.read': "List the organisation's spaces",
    'tenant.spaces.manage':
      'Manage a space without being its member: its settings and members, but not its owners or its remote; measure, disable and enable it',
    'tenant.spaces.takeover': 'Take over a space (become its owner) or transfer it; audited, and its owners are told',
    'tenant.spaces.delete': 'Delete spaces',
    'tenant.data.view': 'Open an audited, read-only view of a space',
    'tenant.users.viewAs':
      "View the app as a person sees it: read only, for an hour, audited; never personal spaces, drafts or the person's account",
    'tenant.data.export': 'Export spaces and download the exports',
    'tenant.storage.read': 'Read the storage used by the organisation and its people',
    'tenant.recycle.read': 'List the recycle bin',
    'tenant.recycle.restore': 'Restore an item of the recycle bin',
    'tenant.bulk.run': 'Confirm and run bulk actions, and follow their jobs',
    'tenant.usage.read': 'Read the usage of the organisation',
    'tenant.audit.read': 'Read the audit log',
    'tenant.tokens.read': "List people's API tokens and app authorizations",
    'tenant.tokens.revoke': "Revoke people's API tokens and app authorizations",
    'tenant.permissions.read': 'List the permission keys',
    'tenant.github.manage':
      "Install the site's GitHub App on the organisation's GitHub account, and see, change or disconnect its installations",
    'tenant.storage.manage':
      "See, set, check and remove the organisation's storage target: the GitHub organisation its spaces' repositories are made in",
    'tenant.daily.manage': "See, switch on, write, try and remove the organisation's own daily text interfaces",
    'tenant.captcha.manage': "See, set, try and remove the organisation's own captcha provider and its keys",
    // Only the built-in administrator holds these four; the built-in role's list shows them.
    'tenant.roles.manage':
      "Make, change, delete and give the organisation's roles and the roles of its spaces; held by the built-in administrator only",
    'tenant.signin.manage':
      "Add, change, test and remove the organisation's own single sign-on providers, and route its verified domains to them; held by the built-in administrator only",
    'tenant.mail.manage':
      "See, change and remove the organisation's own mail server, and send a test message through it; held by the built-in administrator only",
    'tenant.domains.manage':
      "Claim the organisation's email domains, verify them by DNS, keep others from making organisations on them, and remove them; held by the built-in administrator only",
  },
}
