// An organisation's storage target (3.6): the GitHub organisation its new spaces' repositories are made in, and its state.

import type { StorageTargetMessages } from '../storageTargetTypes.ts'

export const storageTargetEn: StorageTargetMessages = {
  title: 'Storage target',
  cancel: 'Cancel',
  intro:
    "The organisation's spaces can have their repositories made in its own GitHub organisation: one private repository for each space, made through the organisation's own installation of the PetalBook App. Choose the installation here; spaces that exist are not moved.",
  loadFailed: 'Could not load the storage target',
  noInstallations:
    "No GitHub installation to use yet. Install the App on the organisation's GitHub organisation in the GitHub tab first.",
  goInstall: 'Connect GitHub',
  current: 'In use',
  none: 'No storage target yet: new spaces cannot be made in the organisation’s own GitHub.',
  owner: 'GitHub organisation',
  installation: 'GitHub installation',
  installationPick: 'Choose an installation',
  prefix: 'Repository name prefix',
  prefixHelp: 'Only for spaces made from now on, for example “notes-”. May be empty.',
  prefixInvalid: 'Lowercase letters, digits and dashes, up to 20 characters, starting with a letter or a digit.',
  spaces: (n: number) => (n === 1 ? '1 space is made here' : `${n} spaces are made here`),
  checked: (at: string) => `Checked ${at}`,
  neverChecked: 'Not checked yet',
  states: { checking: 'Checking', ok: 'Working', broken: 'Not working' },
  reasons: {
    suspended: 'The installation is suspended on GitHub.',
    not_installed:
      'The App was uninstalled from the GitHub organisation, or the installation was disconnected here. Installing it again restores the target.',
    not_organization: 'The installation is not on a GitHub organisation.',
    host_not_allowed: 'This server does not allow that GitHub host.',
    'missing_permission:administration':
      'The installation lacks the Administration (write) permission: accept the App’s new permissions on GitHub.',
    'missing_permission:contents':
      'The installation lacks the Contents (write) permission: accept the App’s new permissions on GitHub.',
    other: 'This target cannot be used right now.',
  },
  warnings: {
    repository_selection_selected:
      'The installation reaches only the repositories chosen for it: a new repository must be added to it on GitHub before its space can sync.',
  },
  save: 'Use this installation',
  change: 'Use this installation instead',
  saving: 'Saving…',
  saved: 'Saved',
  saveFailed: 'Could not save the storage target',
  check: 'Check again',
  checking: 'Checking…',
  checkFailed: 'Could not check the storage target',
  tooSoon: 'Checked a moment ago: try again in a minute.',
  remove: 'Remove the storage target',
  removeTitle: 'Remove the storage target?',
  removeBody: 'New spaces can no longer be made here. Nothing on GitHub is changed.',
  removeConfirm: 'Remove',
  removeFailed: 'Could not remove the storage target',
  inUse: (n: number) =>
    `${n === 1 ? '1 space has its repository' : `${n} spaces have their repositories`} at this target: they stay there, and the target stays until they have moved.`,
  removed: 'Removed',
  old: 'Earlier targets',
  oldHelp: 'Read only: spaces are still on these, and their repositories stay where they are.',
  leftovers: 'Repositories left over',
  leftoversHelp:
    'A space that could not be made left these repositories behind, and the server does not delete what it cannot show to be empty. Delete them on GitHub, or use them for a space.',
  leftoverRole: { content: 'for the space', assets: 'for its attachments' } as Record<string, string>,
  errors: {
    feature_off: 'This organisation may not store its spaces at a target of its own.',
    installation_not_yours: 'That is not one of this organisation’s GitHub installations.',
    not_organization: 'A storage target is a GitHub organisation.',
    host_not_allowed: 'This server does not allow that GitHub host.',
    rate_limited: 'Too many requests: try again in a moment.',
    provider_not_configured: 'This server has no GitHub App set up.',
    forbidden: 'You may not do that.',
  },
}
