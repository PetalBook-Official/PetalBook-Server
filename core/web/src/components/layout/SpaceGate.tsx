import { useEffect } from 'react'
import { Outlet, useLocation, useNavigate, useParams } from 'react-router'
import { rememberSpace, useActiveSpace, useSpaces } from '@/api/hooks'
import { ErrorState, PageFallback } from '@/components/common'
import { TagColorsScope } from '@/components/TagChip'
import { NotFoundPage } from '@/pages/NotFoundPage'
import { inOpenView } from '@/lib/adminView'
import { addressSlug } from '@/lib/orgAddress'
import { t } from '@/i18n'
import { SettingsNoticeBanner } from './SettingsNoticeBanner'
import { StorageNoticeBanner } from './StorageNoticeBanner'
import { SpaceDisabled } from './SpaceDisabled'
import { AdminViewBanner, AdminViewGate } from './AdminView'
import { useTenant } from './TenantProvider'
import { useOtherTenantOfSpace } from './useSpaceTenant'

// Only a space the person can open: anything else is the same "not found",
// whether it does not exist or is someone else's. (An administrator can open
// any space; see useActiveSpace.) A space an administrator switched off is in
// the list, and says so instead of failing on every request.
export function SpaceGate() {
  const { space = '' } = useParams()
  const spaces = useSpaces()
  const { spaces: all, resolving } = useActiveSpace()
  const current = all.find((s) => s.id === space)
  const { pathname } = useLocation()
  // A space the current organization's list does not have may be one of another organization of the person's, or of
  // the personal home: the tab goes there (its verification step first, when it asks for one), and an address that
  // named another organization is written again for the place the space is in. Only then is it not found.
  const inList = spaces.data?.spaces.some((s) => s.id === space)
  const listed = inList ?? true
  const { adopt, current: tab, places } = useTenant()
  const other = useOtherTenantOfSpace(space, !spaces.isPending && !listed, tab, places)
  useEffect(() => {
    if (other.tenant) adopt(other.tenant)
  }, [other.tenant, adopt])
  // The space is in the organization the tab is in: its address says so (a plain link to it is written again, in
  // place, with the organization on it, so that a reload and back and forward keep it).
  const navigate = useNavigate()
  const { search, hash } = useLocation()
  const org = places.find((p) => p.id === tab)
  useEffect(() => {
    if (inList && org && !org.home && addressSlug() === null) navigate({ pathname, search, hash }, { replace: true })
  }, [inList, org, pathname, search, hash, navigate])
  useEffect(() => {
    if (current && !current.disabled) rememberSpace(space)
  }, [current, space])
  // Where it is, before anything of it (an administrator's own way to a space, a view, is asked after).
  // Every way out ends in the space, its organization's verification step, not found, or an error with a retry: the
  // move to the other place (adopt) is made at once, and a question about where the space is that failed says so.
  if (other.failed) return <ErrorState message={other.failed.message} onRetry={other.retry} />
  if (spaces.isPending || other.pending || other.tenant || resolving) return <PageFallback />
  if (spaces.isError && !spaces.data)
    return <ErrorState message={spaces.error.message} onRetry={() => void spaces.refetch()} />
  if (!current) return <NotFoundPage message={t.editor.spaceMissing} />
  if (current.disabled) return <SpaceDisabled space={current} />
  // An administrator who is not a member manages the space but reads it only in an audited view. The settings are the
  // managing: they open without one.
  const outsider = current.role === ''
  if (outsider && !current.permissions.includes('read') && !pathname.endsWith('/settings'))
    return <AdminViewGate space={current} />
  // A new key per space: nothing of the old one stays mounted.
  return (
    <>
      {inOpenView(current) && <AdminViewBanner key={`view:${space}`} space={current} />}
      <StorageNoticeBanner key={`storage:${space}`} />
      <SettingsNoticeBanner key={`notice:${space}`} />
      {/* The tags' colours once for every chip of the space's pages (a list of hundreds of them among them). */}
      <TagColorsScope key={`tags:${space}`}>
        <Outlet key={space} />
      </TagColorsScope>
    </>
  )
}
