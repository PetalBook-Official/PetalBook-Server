// An organization's custom roles and who holds them (docs/api.md, "Custom roles of an organisation"), and what a space
// offers as a role. The rules the server keeps that a page shows (the name, the keys, the limit, a held space role
// needing a replacement) are kept here; "nobody gives more than they hold" is not: a test that needs that refusal says
// so with `fx.fail`.

import registries from '../../generated/registries.json' with { type: 'json' }
import type {
  BuiltInOrgRole,
  BuiltInSpaceRole,
  CustomRole,
  HeldRole,
  HeldRoleList,
  Permission,
  RoleDetail,
  RoleHolder,
} from '../../types.ts'
import type { RoleRec } from '../data/admin.ts'
import type { FixtureData, SpaceData } from '../data/model.ts'
import { Refusal, find, newId, remove, reply, rfc3339, type Ctx, type Route } from '../kit.ts'

const A = (c: Ctx) => c.data.admin
const TENANT_KEYS = registries.permissions.filter((p) => p.scope === 'tenant')
const GRANTABLE = new Set(TENANT_KEYS.filter((p) => !p.builtInOnly).map((p) => p.name))
const SPACE_KEYS: Record<string, Permission> = {
  'space.read': 'read',
  'space.write': 'write',
  'space.members.manage': 'members',
  'space.manage': 'manage',
}
const RESERVED = ['admin', 'member', 'viewer', 'owner', 'editor']
const LIMITS = { roles: 50, perPerson: 20, name: 64, description: 200 }

export const BUILT_IN: BuiltInOrgRole[] = [
  { name: 'admin', keys: TENANT_KEYS.map((p) => p.name) },
  { name: 'member', keys: ['tenant.spaces.create'] },
  { name: 'viewer', keys: [] },
]
export const SPACE_BUILT_IN: BuiltInSpaceRole[] = [
  {
    name: 'owner',
    keys: ['space.read', 'space.write', 'space.members.manage', 'space.manage'],
    permissions: ['read', 'write', 'members', 'manage'],
  },
  { name: 'editor', keys: ['space.read', 'space.write'], permissions: ['read', 'write'] },
  { name: 'viewer', keys: ['space.read'], permissions: ['read'] },
]

export const permissionsOfKeys = (keys: string[]): Permission[] =>
  Object.entries(SPACE_KEYS)
    .filter(([k]) => keys.includes(k))
    .map(([, p]) => p)

const rolesOf = (d: FixtureData, tenant: string): RoleRec[] => (d.admin.roles[tenant] ??= [])
const spacesOf = (d: FixtureData, tenant: string): SpaceData[] =>
  [...d.spaces, ...d.admin.otherSpaces].filter((s) => s.tenant === tenant)

// The members and the groups of the organization's spaces that hold a space role: one row for each space.
function spaceHolds(d: FixtureData, tenant: string, id: string) {
  const people: (RoleHolder & { space: string })[] = []
  const groups: (RoleHolder & { space: string })[] = []
  for (const s of spacesOf(d, tenant)) {
    for (const m of d.area.members[s.info.id] ?? [])
      if (m.role === id) {
        const u = d.auth.users.find((x) => x.id === m.userId)
        people.push({
          kind: 'user',
          id: m.userId,
          name: u?.name ?? '',
          username: u?.username ?? '',
          space: s.info.id,
          spaceName: s.info.name,
          since: '2026-11-20T08:00:00Z',
        })
      }
    for (const g of d.area.spaceGroups[s.info.id] ?? [])
      if (g.role === id)
        groups.push({
          kind: 'group',
          id: g.groupId,
          name: d.admin.groups.find((x) => x.id === g.groupId)?.name ?? '',
          space: s.info.id,
          spaceName: s.info.name,
          since: '2026-11-20T08:00:00Z',
        })
  }
  return { people, groups }
}

function view(d: FixtureData, tenant: string, r: RoleRec): CustomRole {
  const base = {
    id: r.id,
    scope: r.scope,
    name: r.name,
    description: r.description,
    keys: r.keys,
    created: r.created,
    updated: r.updated,
  }
  if (r.scope === 'tenant')
    return {
      ...base,
      people: r.holders.filter((h) => h.kind === 'user').length,
      groups: r.holders.filter((h) => h.kind === 'group').length,
    }
  const held = spaceHolds(d, tenant, r.id)
  return {
    ...base,
    permissions: permissionsOfKeys(r.keys),
    people: held.people.length,
    groups: held.groups.length,
    // The server leaves it out for a role no space holds.
    ...(held.people.length + held.groups.length > 0
      ? { spaces: new Set([...held.people, ...held.groups].map((h) => h.space)).size }
      : {}),
  }
}

const byName = (a: RoleRec, b: RoleRec) => a.name.toLowerCase().localeCompare(b.name.toLowerCase())

// A tenant the console knows and that is not the personal home.
function tenantOf(c: Ctx): string {
  const id = c.params.tenant
  if (id === '0000000000' || !A(c).tenants.some((t) => t.id === id))
    throw new Refusal(404, 'not_found', 'no such tenant')
  return id
}
const roleOf = (c: Ctx, tenant: string) => find(rolesOf(c.data, tenant), (r) => r.id === c.params.id, 'the role')

// The rules of a name, a description and keys; a refusal is 400 invalid_role.
function check(
  c: Ctx,
  tenant: string,
  level: 'tenant' | 'space',
  input: { name?: unknown; description?: unknown; keys?: unknown },
  own?: RoleRec,
) {
  if (input.name !== undefined) {
    const name = String(input.name).trim()
    if (name === '' || [...name].length > LIMITS.name || RESERVED.includes(name.toLowerCase()))
      throw new Refusal(400, 'invalid_role', 'That name is not allowed.')
    if (rolesOf(c.data, tenant).some((r) => r !== own && r.name.toLowerCase() === name.toLowerCase()))
      throw new Refusal(409, 'role_exists', 'A role with that name exists.')
  }
  if (input.description !== undefined && [...String(input.description)].length > LIMITS.description)
    throw new Refusal(400, 'invalid_role', 'The description is too long.')
  if (input.keys !== undefined) {
    const keys = input.keys as string[]
    const ok =
      level === 'tenant'
        ? keys.every((k) => GRANTABLE.has(k))
        : keys.every((k) => k in SPACE_KEYS) && keys.includes('space.read')
    if (!Array.isArray(keys) || !ok) throw new Refusal(400, 'invalid_role', 'Those keys are not allowed.')
  }
}

// GET …/roles?heldBy=user:{id}|group:{id}: the organisation roles a person or a group holds, directly and (for a person)
// through their groups. Someone of another organisation is held by none of this one's roles, so the list is empty.
function heldRoles(c: Ctx, tenant: string, heldBy: string): HeldRoleList {
  const [kind, ...rest] = heldBy.split(':')
  const id = rest.join(':')
  if ((kind !== 'user' && kind !== 'group') || id === '' || c.query.get('level') === 'space')
    throw new Refusal(400, 'invalid', 'heldBy is user:{id} or group:{id}.')
  const mine = kind === 'user' ? A(c).groups.filter((g) => g.members.includes(id)) : []
  const roles: HeldRole[] = []
  for (const r of [...rolesOf(c.data, tenant)].filter((x) => x.scope === 'tenant').sort(byName)) {
    const direct = r.holders.some((h) => h.kind === kind && h.id === id)
    const via = mine.filter((g) => r.holders.some((h) => h.kind === 'group' && h.id === g.id))
    if (!direct && via.length === 0) continue
    roles.push({
      id: r.id,
      scope: 'tenant',
      name: r.name,
      description: r.description,
      keys: r.keys,
      created: r.created,
      updated: r.updated,
      direct,
      viaGroups: via.map((g) => ({ id: g.id, name: g.name })),
    })
  }
  return { roles }
}

export const roleRoutes: Route[] = [
  [
    'GET',
    '/api/admin/tenants/:tenant/roles',
    (c) => {
      const tenant = tenantOf(c)
      const heldBy = c.query.get('heldBy')
      if (heldBy !== null) return heldRoles(c, tenant, heldBy)
      const level = c.query.get('level')
      if (level !== null && level !== 'tenant' && level !== 'space')
        throw new Refusal(400, 'invalid_role', 'Level is tenant or space.')
      return {
        roles: [...rolesOf(c.data, tenant)]
          .filter((r) => !level || r.scope === level)
          .sort(byName)
          .map((r) => view(c.data, tenant, r)),
        builtIn: BUILT_IN,
        spaceBuiltIn: SPACE_BUILT_IN,
        limits: LIMITS,
      }
    },
  ],
  [
    'POST',
    '/api/admin/tenants/:tenant/roles',
    (c) => {
      const tenant = tenantOf(c)
      const level = (c.body.scope ?? 'tenant') as 'tenant' | 'space'
      if (level !== 'tenant' && level !== 'space') throw new Refusal(400, 'invalid_role', 'Scope is tenant or space.')
      check(c, tenant, level, { name: c.body.name ?? '', description: c.body.description, keys: c.body.keys ?? [] })
      if (rolesOf(c.data, tenant).filter((r) => r.scope === level).length >= LIMITS.roles)
        throw new Refusal(409, 'role_limit', 'That is as many roles as an organisation may have.')
      const at = rfc3339(c.now())
      const role: RoleRec = {
        id: newId(c.data, '01JR'),
        scope: level,
        name: String(c.body.name).trim(),
        description: String(c.body.description ?? '').trim(),
        keys: c.body.keys ?? [],
        created: at,
        updated: at,
        holders: [],
      }
      rolesOf(c.data, tenant).push(role)
      return reply(201, { role: view(c.data, tenant, role) })
    },
  ],
  [
    'GET',
    '/api/admin/tenants/:tenant/roles/:id',
    (c): RoleDetail => {
      const tenant = tenantOf(c)
      const r = roleOf(c, tenant)
      if (r.scope === 'space') {
        const held = spaceHolds(c.data, tenant, r.id)
        return { role: view(c.data, tenant, r), holders: held }
      }
      const holder = (h: RoleRec['holders'][number]): RoleHolder => {
        if (h.kind === 'user') {
          const u = c.data.auth.users.find((x) => x.id === h.id)
          return { kind: 'user', id: h.id, name: u?.name ?? '', username: u?.username ?? '', since: h.since }
        }
        return {
          kind: 'group',
          id: h.id,
          name: c.data.admin.groups.find((x) => x.id === h.id)?.name ?? '',
          since: h.since,
        }
      }
      return {
        role: view(c.data, tenant, r),
        holders: {
          people: r.holders.filter((h) => h.kind === 'user').map(holder),
          groups: r.holders.filter((h) => h.kind === 'group').map(holder),
        },
      }
    },
  ],
  [
    'PATCH',
    '/api/admin/tenants/:tenant/roles/:id',
    (c) => {
      const tenant = tenantOf(c)
      const r = roleOf(c, tenant)
      check(c, tenant, r.scope, c.body, r)
      // A space role that spaces use is not given the management of a space.
      if (
        r.scope === 'space' &&
        Array.isArray(c.body.keys) &&
        c.body.keys.includes('space.manage') &&
        !r.keys.includes('space.manage')
      ) {
        const v = view(c.data, tenant, r)
        if (v.people + v.groups > 0)
          throw new Refusal(
            409,
            'role_in_use',
            'Spaces already use this role, so it cannot be given the management of a space. Make a new role for that.',
          )
      }
      if (c.body.name !== undefined) r.name = String(c.body.name).trim()
      if (c.body.description !== undefined) r.description = String(c.body.description).trim()
      if (c.body.keys !== undefined) r.keys = c.body.keys
      r.updated = rfc3339(c.now())
      return { role: view(c.data, tenant, r) }
    },
  ],
  [
    'DELETE',
    '/api/admin/tenants/:tenant/roles/:id',
    (c) => {
      const tenant = tenantOf(c)
      const r = roleOf(c, tenant)
      const replace = c.query.get('replaceWith')
      if (replace !== null && replace !== 'viewer' && replace !== 'editor')
        throw new Refusal(400, 'invalid_role', 'replaceWith is viewer or editor.')
      if (r.scope === 'space') {
        const v = view(c.data, tenant, r)
        if (v.people + v.groups > 0) {
          if (!replace)
            throw new Refusal(409, 'role_in_use', 'Members or groups of spaces hold this role.', {
              members: v.people,
              groups: v.groups,
              spaces: v.spaces ?? 0,
            })
          for (const s of spacesOf(c.data, tenant)) {
            for (const m of c.data.area.members[s.info.id] ?? []) if (m.role === r.id) m.role = replace
            for (const g of c.data.area.spaceGroups[s.info.id] ?? []) if (g.role === r.id) g.role = replace
          }
        }
      }
      remove(rolesOf(c.data, tenant), r)
    },
  ],
  [
    'PUT',
    '/api/admin/tenants/:tenant/roles/:id/holders/:kind/:subject',
    (c) => {
      const tenant = tenantOf(c)
      const r = roleOf(c, tenant)
      if (r.scope === 'space') throw new Refusal(400, 'invalid_role', 'A space role is given in a space.')
      const { kind, subject } = c.params
      if (kind === 'user') {
        if (!(A(c).members[tenant] ?? []).some((m) => m.userId === subject))
          throw new Refusal(404, 'not_found', 'not a member')
        const mine = rolesOf(c.data, tenant).filter((x) => x.holders.some((h) => h.kind === 'user' && h.id === subject))
        if (mine.length >= LIMITS.perPerson && !mine.includes(r))
          throw new Refusal(409, 'role_limit', 'A person holds at most 20 roles directly.')
      } else if (kind !== 'group' || !A(c).groups.some((g) => g.id === subject)) {
        throw new Refusal(404, 'not_found', 'no such group')
      }
      if (!r.holders.some((h) => h.kind === kind && h.id === subject))
        r.holders.push({ kind: kind as 'user' | 'group', id: subject, since: rfc3339(c.now()) })
    },
  ],
  [
    'DELETE',
    '/api/admin/tenants/:tenant/roles/:id/holders/:kind/:subject',
    (c) => {
      const tenant = tenantOf(c)
      const r = roleOf(c, tenant)
      const h = r.holders.find((x) => x.kind === c.params.kind && x.id === c.params.subject)
      if (!h) throw new Refusal(404, 'not_found', 'not held')
      remove(r.holders, h)
    },
  ],

  // What a space offers as a role: the built-in three, then its organization's space roles; `assignable` is whether the
  // caller holds every permission of it in the space.
  [
    'GET',
    '/api/spaces/:space/roles',
    (c) => {
      const s =
        c.data.spaces.find((x) => x.info.id === c.params.space) ??
        c.data.admin.otherSpaces.find((x) => x.info.id === c.params.space)
      if (!s) throw new Refusal(404, 'not_found', 'no such space')
      const mine = new Set<Permission>(s.info.permissions)
      const mk = (id: string, name: string, description: string, builtIn: boolean, permissions: Permission[]) => ({
        id,
        name,
        description,
        builtIn,
        permissions,
        assignable: permissions.every((p) => mine.has(p)),
      })
      const custom = s.tenant
        ? rolesOf(c.data, s.tenant)
            .filter((r) => r.scope === 'space')
            .sort(byName)
            .map((r) => mk(r.id, r.name, r.description, false, permissionsOfKeys(r.keys)))
        : []
      return {
        roles: [...SPACE_BUILT_IN.map((r) => mk(r.name, r.name, '', true, r.permissions)), ...custom],
      }
    },
  ],
]
