// The keys a custom role may hold, from the server's registry (api/generated/registries.json) and their words
// (i18n/roles): grouped by area for the role editor's checklist. A key that only the built-in administrator holds is not
// offered; a key behind a feature the organisation lacks is offered disabled, with the feature's name.

import registries from '../api/generated/registries.json' with { type: 'json' }
import type { Permission } from '@/api/types'
import { featureName } from '@/i18n/featureNames'
import { tr } from '@/i18n/roles'

export type KeyArea = keyof typeof tr.editor.areas

// Which area of the checklist a key is in. A key the table does not know goes to "other", so a new key of the server is
// offered (with the server's own description) before this file hears of it.
const AREA: Record<string, KeyArea> = {
  'tenant.users.read': 'people',
  'tenant.users.manage': 'people',
  'tenant.users.delete': 'people',
  'tenant.users.viewAs': 'people',
  'tenant.invites.manage': 'people',
  'tenant.tokens.read': 'people',
  'tenant.tokens.revoke': 'people',
  'tenant.groups.read': 'groups',
  'tenant.groups.manage': 'groups',
  'tenant.spaces.create': 'spaces',
  'tenant.spaces.read': 'spaces',
  'tenant.spaces.manage': 'spaces',
  'tenant.spaces.takeover': 'spaces',
  'tenant.spaces.delete': 'spaces',
  'tenant.data.view': 'data',
  'tenant.data.export': 'data',
  'tenant.storage.read': 'data',
  'tenant.storage.manage': 'data',
  'tenant.recycle.read': 'data',
  'tenant.recycle.restore': 'data',
  'tenant.bulk.run': 'data',
  'tenant.usage.read': 'data',
  'tenant.audit.read': 'data',
  'tenant.captcha.manage': 'signin',
  'tenant.settings.read': 'settings',
  'tenant.settings.write': 'settings',
  'tenant.permissions.read': 'settings',
  'tenant.github.manage': 'settings',
  'tenant.daily.manage': 'settings',
}
const AREAS: readonly KeyArea[] = ['people', 'groups', 'spaces', 'data', 'signin', 'settings', 'other']

export interface KeyInfo {
  name: string
  // The feature the key needs ("" for none).
  feature: string
  text: string
}
export interface KeyGroup {
  area: KeyArea
  label: string
  keys: KeyInfo[]
}

const TEXTS = tr.keyText as Record<string, string>

// The organisation keys a custom role may hold, grouped by area in the registry's order.
export function grantableGroups(): KeyGroup[] {
  const by = new Map<KeyArea, KeyInfo[]>()
  for (const p of registries.permissions) {
    if (p.scope !== 'tenant' || p.builtInOnly) continue
    const area = AREA[p.name] ?? 'other'
    const list = by.get(area) ?? []
    list.push({ name: p.name, feature: p.feature, text: TEXTS[p.name] ?? p.description })
    by.set(area, list)
  }
  return AREAS.filter((a) => by.has(a)).map((area) => ({ area, label: tr.editor.areas[area], keys: by.get(area)! }))
}

// The grantable organisation keys' names.
export const grantableKeys = (): string[] => grantableGroups().flatMap((g) => g.keys.map((k) => k.name))

// The words for any organisation key (a built-in role's list shows keys a custom role may not hold).
export function keyText(name: string): string {
  return TEXTS[name] ?? registries.permissions.find((p) => p.name === name)?.description ?? name
}

// What a feature is called, for the reason a key is disabled.
export const featureLabel = (feature: string): string => featureName(feature) ?? feature

// The four permissions of a space role, with the key each is held as.
export const SPACE_KEYS: readonly { key: string; permission: Permission }[] = [
  { key: 'space.read', permission: 'read' },
  { key: 'space.write', permission: 'write' },
  { key: 'space.members.manage', permission: 'members' },
  { key: 'space.manage', permission: 'manage' },
]
