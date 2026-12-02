import { useSession } from '@/api/hooks'
import { ApiError } from '@/api/client'
import { can, ownTenantOf } from '@/lib/access'
import { tr } from '@/i18n/roles'
import { useAcrossSite, useScope } from '../TenantScope'
import { useConsoleFeature } from '../useConsoleFeature'

// The tenant made with the server: its people are no organisation's, and it has no roles.
const DEFAULT_TENANT_ID = '0000000000'

// Whether the console offers an organisation's roles here, and for which organisation: the one whose scope the console
// is in, else the administrator's own. The whole site's console has none, nor has the default tenant; the capability must
// not be off. Reading takes `tenant.users.read` (an administrator who holds `tenant.roles.manage` holds it too); making,
// changing, deleting and giving take `tenant.roles.manage`, which only the built-in administrator holds.
export function useRolesAccess() {
  const scope = useScope()
  const site = useAcrossSite()
  const me = useSession().data?.user
  const own = ownTenantOf(me)?.id ?? ''
  const tenant = scope ?? (site ? '' : own)
  const feature = useConsoleFeature('features.customRoles')
  const org = tenant !== '' && tenant !== DEFAULT_TENANT_ID
  const canRead = can(me, 'tenant.users.read') || can(me, 'tenant.roles.manage')
  return {
    tenant,
    // Whether the answer is not known yet (the features of the organisation are being read).
    pending: org && canRead && feature === undefined,
    // Known to be on (not asked yet counts as off: nothing is shown before it is known).
    available: org && feature === true && canRead,
    canManage: org && feature === true && can(me, 'tenant.roles.manage'),
  }
}

// What a refusal of a role call means, in plain words (the server's own codes have their texts: the four of roles say
// what is wrong with the name, the keys, the limit or the use). `forbidden` with `reason: "outranked"` is the rule that
// nobody gives more than they hold.
export function roleError(e: unknown): string {
  if (!(e instanceof ApiError)) return tr.errors.failed
  const reason = (e.body as { reason?: unknown } | undefined)?.reason
  switch (e.code) {
    case 'forbidden':
      return reason === 'outranked' ? tr.errors.outranked : e.message || tr.errors.failed
    case 'takeover_required':
      return tr.errors.takeover
    case 'role_in_use':
      // Only a change of the keys of a role that spaces use is asked here: deleting one has its own dialog.
      return tr.errors.spaceRoleInUse
    case 'not_found':
      return tr.errors.notFound
    case 'feature_off':
      return tr.errors.featureOff
    default:
      return e.message || tr.errors.failed
  }
}
