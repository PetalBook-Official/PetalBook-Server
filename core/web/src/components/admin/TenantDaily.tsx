import { useState } from 'react'
import { toast } from 'sonner'
import { usePutSetting, useTenantDaily, useTenantSettings } from '@/api/admin'
import { ApiError } from '@/api/client'
import { useSession } from '@/api/hooks'
import type { TenantSetting } from '@/api/types'
import { FormMessage } from '@/components/auth/Field'
import { ErrorState, PageFallback } from '@/components/common'
import { SettingsSection } from '@/components/settings/SettingsParts'
import { Switch } from '@/components/ui/switch'
import { t } from '@/i18n'
import { tm } from '@/i18n/mail'
import { ApisSection, BuiltinSection } from './DailyPanel'
import { useScope } from './TenantScope'
import { ownTenantOf } from '@/lib/access'

const to = tm.orgDaily
const OWN_DAILY = 'features.ownDaily'
const USE_SITE_APIS = 'daily.useSiteApis'

// An organisation's own daily text interfaces (3.6, docs/api.md "Daily text: /api/admin/tenants/{tenant}/daily"), in
// its console: the tenant whose scope the console is in, or the administrator's own.
export function OrgDaily() {
  const scope = useScope()
  const own = ownTenantOf(useSession().data?.user)?.id ?? ''
  return (
    <div className="max-w-3xl">
      <TenantDaily tenant={scope ?? own} />
    </div>
  )
}

// One component for the organisation's console and the site's page of a tenant: whether the organisation has the
// feature, whose interfaces its people get now, the switch for the site's, and its own interfaces.
export function TenantDaily({ tenant }: { tenant: string }) {
  const settings = useTenantSettings(tenant)
  const off = settings.data?.settings.find((s) => s.key === OWN_DAILY)?.effective === false
  const useSite = settings.data?.settings.find((s) => s.key === USE_SITE_APIS)
  if (settings.isPending) return <PageFallback />
  if (settings.isError) return <ErrorState message={to.loadFailed} onRetry={() => void settings.refetch()} />
  return (
    <div className="grid w-full min-w-0 grid-cols-1 gap-8" data-slot="tenant-daily">
      {off ? (
        <SettingsSection title={to.title}>
          <p className="text-sm text-muted-foreground" data-slot="org-daily-off">
            {to.notAllowed}
          </p>
        </SettingsSection>
      ) : (
        <Own tenant={tenant} />
      )}
      {useSite && <UseSiteApis tenant={tenant} setting={useSite} />}
    </div>
  )
}

function Own({ tenant }: { tenant: string }) {
  const daily = useTenantDaily(tenant)
  if (daily.isPending) return <PageFallback />
  if (daily.isError)
    return (
      <ErrorState message={t.fmt.labelled(to.loadFailed, daily.error.message)} onRetry={() => void daily.refetch()} />
    )
  const data = daily.data
  return (
    <>
      <SettingsSection title={to.title} description={to.help}>
        <p
          role="status"
          data-slot="org-daily-source"
          data-source={data.source}
          className="rounded-lg border bg-muted/40 p-3 text-sm break-words text-muted-foreground"
        >
          {to.source[data.source]}
        </p>
      </SettingsSection>
      <BuiltinSection data={data} tenant={tenant} />
      <ApisSection data={data} tenant={tenant} />
    </>
  )
}

// daily.useSiteApis as the organisation is allowed to change it: a lock forces the site's value, and a restriction
// lets it be turned off and not on again (a boolean has nothing else to restrict). The site's note is shown with it.
function UseSiteApis({ tenant, setting }: { tenant: string; setting: TenantSetting }) {
  const put = usePutSetting()
  const [error, setError] = useState('')
  const on = setting.effective !== false
  const rule = setting.reason
  const locked = rule?.mode === 'lock'
  const onlyOff = rule?.mode === 'restrict'
  const change = (next: boolean) => {
    setError('')
    put.mutate(
      { tenant, key: USE_SITE_APIS, value: next },
      {
        onSuccess: () => toast.success(to.useSite.saved),
        onError: (e) => setError(e instanceof ApiError ? e.message || to.useSite.failed : to.useSite.failed),
      },
    )
  }
  const why = locked ? (on ? to.useSite.lockedOn : to.useSite.lockedOff) : onlyOff ? to.useSite.onlyOff : ''
  return (
    <SettingsSection title={to.useSite.title} id={`org-daily-usesite-${tenant}`}>
      <div className="grid gap-2" data-slot="org-daily-usesite">
        <label className="flex items-start gap-3 text-sm">
          <Switch
            checked={on}
            onCheckedChange={change}
            disabled={put.isPending || locked || (onlyOff && !on)}
            aria-label={to.useSite.label}
            className="mt-0.5"
          />
          <span>
            {to.useSite.label}
            <span className="block text-xs text-muted-foreground">{to.useSite.help}</span>
          </span>
        </label>
        {why && (
          <p className="text-xs text-muted-foreground" data-slot="org-daily-usesite-rule">
            {why}
            {rule?.note ? ` ${rule.note}` : ''}
          </p>
        )}
        <FormMessage>{error}</FormMessage>
      </div>
    </SettingsSection>
  )
}
