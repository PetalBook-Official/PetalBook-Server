// Joining and leaving organizations as an account that exists (docs/api.md, "Joining, leaving, and creating
// organisations"): what the person may join, asking to, accepting an invitation, making an organization of their own,
// and leaving or being taken out with its plan. The fixture's organizations are the console's (data/admin.ts), where
// each one's memberships are kept.

import type { MembershipRemovalPlan } from '../../types.ts'
import type { Ctx, Route } from '../kit.ts'
import { Refusal, add, find, newId, remove, reply, rfc3339 } from '../kit.ts'
import { membershipsOf, tenantOfSpace } from '../places.ts'
import { current } from './auth.ts'

const me = (c: Ctx) => {
  const u = current(c.data.auth)
  if (!u) throw new Refusal(401, 'unauthenticated', 'sign in first')
  return u
}

const tenantOf = (c: Ctx, name: string) => c.data.admin.tenants.find((t) => t.id === name || t.slug === name)

// What taking the person out of the tenant would do, from the spaces of it the fixture holds: the ones they own with
// others in them need an heir (when none is named), with the space's first editor who is an active member suggested;
// the ones nobody else is in are recycled, the rest are left.
function planOf(c: Ctx, tenant: string, user: string): MembershipRemovalPlan {
  const t = find(c.data.admin.tenants, (x) => x.id === tenant, 'the organization')
  const rows = c.data.admin.members[tenant] ?? []
  const target = find(c.data.auth.users, (u) => u.id === user, 'the person')
  const mine = c.data.spaces.filter((s) => tenantOfSpace(s) === tenant && !s.info.personal)
  const plan: MembershipRemovalPlan = {
    tenant: { id: t.id, slug: t.slug, name: t.name },
    user: { id: target.id, username: target.username },
    recycle: [],
    transfer: [],
    leave: [],
    revoke: { tokens: 0, grants: 0, groups: 0 },
    needsHeir: [],
    blockers: [],
    bytes: 0,
    recycleDays: 30,
    // The fixture's stand-in: a person leaving who has neither a password nor a passkey.
    onlyWayIn: user === c.data.auth.signedIn && !target.password && !target.passkeys,
  }
  for (const s of mine) {
    const space = { id: s.info.id, name: s.info.name }
    if (s.info.role !== 'owner') plan.leave.push({ space, role: s.info.role })
    else if (rows.length <= 1) plan.recycle.push({ space, bytes: 0 })
    else {
      const editor = (c.data.area.members[s.info.id] ?? []).find(
        (x) =>
          x.role === 'editor' &&
          x.userId !== user &&
          rows.some((r) => r.userId === x.userId && r.state === 'active' && r.role !== 'viewer'),
      )
      const who = editor && c.data.auth.users.find((u) => u.id === editor.userId)
      plan.needsHeir.push({ ...space, suggested: who ? { id: who.id, username: who.username } : null })
    }
  }
  const m = rows.find((x) => x.userId === user)
  if (
    m?.role === 'admin' &&
    m.state === 'active' &&
    !rows.some((x) => x.userId !== user && x.role === 'admin' && x.state === 'active')
  )
    plan.blockers.push({ reason: 'last_admin' })
  return plan
}

const madeTenant = (c: Ctx, ref: { id: string; slug: string; name: string }) => {
  const t = { ...c.data.admin.tenants[0], ...ref, default: false, origin: 'admin' as const }
  c.data.admin.tenants.push(t)
  return t
}

function takeOut(c: Ctx, tenant: string, user: string) {
  const plan = planOf(c, tenant, user)
  if (plan.blockers.length) throw new Refusal(409, 'last_admin', 'An organization keeps at least one administrator.')
  const given = (c.body?.transfers ?? {}) as Record<string, string>
  const missing = plan.needsHeir.filter((s) => !given[s.id] && !c.body?.heir)
  if (missing.length)
    throw new Refusal(409, 'heir_required', 'They are the only owner of a space of this organization.', {
      spaces: missing,
    })
  const rows = c.data.admin.members[tenant] ?? []
  const row = rows.find((x) => x.userId === user)
  if (row) remove(rows, row)
  return reply(204)
}

export const orgRoutes: Route[] = [
  [
    'GET',
    '/api/account/joinable',
    (c) => ({ organizations: c.data.auth.joinable, canCreate: c.data.auth.orgCreation }),
  ],
  [
    'POST',
    '/api/join-requests',
    (c) => {
      const u = me(c)
      const name = String(c.body?.tenant ?? '')
      const j = c.data.auth.joinable.find((x) => (x.tenant.id === name || x.tenant.slug === name) && x.join !== 'sso')
      // An organization the fixture lists to join is made when the person joins it.
      const t = j && (tenantOf(c, j.tenant.id) ?? madeTenant(c, j.tenant))
      if (!t || !j)
        throw new Refusal(
          403,
          'join_not_allowed',
          'Your verified addresses do not let you join this organization this way.',
        )
      if (membershipsOf(c.data, u.id).some((m) => m.id === t.id))
        throw new Refusal(409, 'already_member', 'You are in this organization already.')
      if (j.join === 'auto') {
        add((c.data.admin.members[t.id] ??= []), {
          userId: u.id,
          role: 'member',
          via: 'domain',
          state: 'active',
          emergency: false,
          joined: rfc3339(c.now()),
        })
        c.data.auth.joinable = c.data.auth.joinable.filter((x) => x !== j)
        return reply(201, { joined: true, tenant: j.tenant })
      }
      if (j.request?.state === 'pending')
        throw new Refusal(409, 'join_pending', 'You have asked to join this organization already.')
      j.request = {
        id: newId(c.data, 'jr'),
        state: 'pending',
        created: rfc3339(c.now()),
        expires: rfc3339(c.now() + 30 * 86_400_000),
      }
      return reply(202, { request: j.request, tenant: j.tenant })
    },
  ],
  [
    'DELETE',
    '/api/account/join-requests/:id',
    (c) => {
      const j = c.data.auth.joinable.find((x) => x.request?.id === c.params.id)
      if (!j) throw new Refusal(404, 'not_found', 'No such request.')
      j.request = null
      return reply(204)
    },
  ],
  [
    'POST',
    '/api/account/invites/accept',
    (c) => {
      const u = me(c)
      const inv = c.data.auth.invite
      if (!inv || inv.token !== c.body?.token) throw new Refusal(404, 'not_found', 'That invite is not valid.')
      if (!inv.tenant) throw new Refusal(403, 'invite_new_account', 'This invitation makes a new account.')
      if (membershipsOf(c.data, u.id).some((m) => m.id === inv.tenant!.id))
        throw new Refusal(409, 'already_member', 'You are in this organization already.')
      add((c.data.admin.members[inv.tenant.id] ??= []), {
        userId: u.id,
        role: inv.role,
        via: 'invite',
        state: 'active',
        emergency: false,
        joined: rfc3339(c.now()),
      })
      return reply(201, { tenant: inv.tenant, role: inv.role })
    },
  ],
  [
    'POST',
    '/api/tenants',
    (c) => {
      const u = me(c)
      if (!c.data.auth.orgCreation) throw new Refusal(403, 'feature_off', 'Making an organization is not turned on.')
      const slug = String(c.body?.slug ?? '')
      if (!/^[a-z0-9][a-z0-9-]{1,31}$/.test(slug) || !String(c.body?.name ?? '').trim())
        throw new Refusal(400, 'invalid', 'Slug is 2 to 32 characters of a-z, 0-9 and -.')
      if (c.data.admin.tenants.some((t) => t.slug === slug))
        throw new Refusal(409, 'slug_taken', 'That organization address is taken.')
      const id = newId(c.data, 'tn')
      c.data.admin.tenants.push({
        ...c.data.admin.tenants[0],
        id,
        slug,
        name: String(c.body.name).trim(),
        default: false,
        origin: 'self',
      })
      c.data.admin.members[id] = [
        { userId: u.id, role: 'admin', via: 'created', state: 'active', emergency: false, joined: rfc3339(c.now()) },
      ]
      return reply(201, { tenant: { id, slug, name: String(c.body.name).trim() }, role: 'admin' })
    },
  ],
  [
    'GET',
    '/api/account/tenants/:tenant/leave',
    (c) => {
      const u = me(c)
      const t = tenantOf(c, c.params.tenant)
      if (!t || !membershipsOf(c.data, u.id).some((m) => m.id === t.id))
        throw new Refusal(404, 'not_found', 'No such tenant.')
      return planOf(c, t.id, u.id)
    },
  ],
  [
    'DELETE',
    '/api/account/tenants/:tenant',
    (c) => {
      const u = me(c)
      const t = tenantOf(c, c.params.tenant)
      if (!t || !membershipsOf(c.data, u.id).some((m) => m.id === t.id))
        throw new Refusal(404, 'not_found', 'No such tenant.')
      return takeOut(c, t.id, u.id)
    },
  ],
  ['GET', '/api/admin/tenants/:tenant/members/:id/removal', (c) => planOf(c, c.params.tenant, c.params.id)],
]
