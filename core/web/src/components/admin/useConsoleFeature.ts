import { useTenantSettings } from '@/api/admin'
import type { FeatureKey } from '@/api/types'
import { useFeature } from '@/lib/features'
import { useTenant } from '@/components/layout/TenantProvider'
import { useScope } from './TenantScope'

// Whether the tenant the console acts in has a feature: false when it is off, true when on, undefined while it is not
// known. A tenant's own administrator, and a site administrator in the whole site, read their own tenant's features
// (GET /api/settings, which takes no scope); a site administrator in a tenant's scope reads that tenant's, from its
// settings, as the server binds a request in the scope to the scoped tenant.
export function useConsoleFeature(key: FeatureKey): boolean | undefined {
  const scope = useScope()
  // A session that holds its organization by its emergency proof reads the features from the organization's settings
  // (an administration route): the app's own list is not open to it.
  const emergency = useTenant().emergency?.tenant ?? null
  const own = useFeature(key)
  const target = scope ?? emergency
  const scoped = useTenantSettings(target ?? '', target !== null)
  if (target === null) return own
  if (scoped.data === undefined) return undefined
  return scoped.data.settings.find((s) => s.key === key)?.effective !== false
}
