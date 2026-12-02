import { describe, expect, it } from 'vitest'
import registries from '../api/generated/registries.json' with { type: 'json' }
import { rolesEn } from '@/i18n/roles/en'
import { rolesZhCN } from '@/i18n/roles/zh-CN'
import { grantableGroups, grantableKeys, keyText } from './roleKeys'
import { tr } from '@/i18n/roles'
import { spaceRoleName } from './roleNames'

// The keys a custom role may hold are the server's registry's, with words in both languages for each.

const grantable = registries.permissions.filter((p) => p.scope === 'tenant' && !p.builtInOnly).map((p) => p.name)
const builtInOnly = registries.permissions.filter((p) => p.builtInOnly).map((p) => p.name)

describe('the keys of the role editor', () => {
  it('offers every organisation key a custom role may hold, once, and none that only the administrator holds', () => {
    expect(grantableKeys().sort()).toEqual([...grantable].sort())
    expect(new Set(grantableKeys()).size).toBe(grantableKeys().length)
    for (const k of builtInOnly) expect(grantableKeys()).not.toContain(k)
    expect(builtInOnly).toContain('tenant.roles.manage')
  })

  it('has a line of words in both languages for each key, and an area for it', () => {
    for (const k of grantable) {
      expect(rolesEn.keyText[k as keyof typeof rolesEn.keyText], `${k} in English`).toBeTruthy()
      expect(rolesZhCN.keyText[k as keyof typeof rolesZhCN.keyText], `${k} in Chinese`).toBeTruthy()
    }
    // Nothing is left to "other": a new key of the server gets an area when it gets its words.
    expect(grantableGroups().map((g) => g.area)).not.toContain('other')
    for (const k of grantable) expect(keyText(k)).not.toBe(k)
  })

  it('knows the words of every key a built-in role holds, the administrator-only ones too, in both languages', () => {
    for (const k of registries.permissions.filter((p) => p.scope === 'tenant').map((p) => p.name)) {
      expect(rolesEn.keyText[k as keyof typeof rolesEn.keyText], `${k} in English`).toBeTruthy()
      expect(rolesZhCN.keyText[k as keyof typeof rolesZhCN.keyText], `${k} in Chinese`).toBeTruthy()
    }
  })

  it("names a space role by the name the server says, else the list's; what no role holds exactly by what it gives", () => {
    expect(spaceRoleName('owner')).not.toBe('')
    expect(spaceRoleName('01JR1', ['read', 'write'], undefined, 'Moderator')).toBe('Moderator')
    expect(spaceRoleName('01JR1', ['read', 'write'], new Map([['01JR1', 'Helper']]))).toBe('Helper')
    expect(spaceRoleName('01JR1', ['read'], new Map([['01JR1', 'Helper']]), 'Moderator')).toBe('Moderator')
    // A role that no longer exists has no name and no permissions: it is not described by what it gives.
    expect(spaceRoleName('01JR1', [])).toBe(tr.space.unknown)
    expect(spaceRoleName('', ['read', 'write'])).toContain('(')
    expect(spaceRoleName('', [])).toBe('')
  })
})
