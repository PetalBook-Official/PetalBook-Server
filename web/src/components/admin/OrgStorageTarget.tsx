import { useId, useState, type FormEvent } from 'react'
import { Link } from 'react-router'
import { CircleAlert, RefreshCw, Trash2 } from 'lucide-react'
import { toast } from 'sonner'
import { ApiError } from '@/api/client'
import { useSession } from '@/api/hooks'
import { useGitHubInstallations } from '@/api/githubInstalls'
import {
  useCheckStorageTarget,
  useDeleteStorageTarget,
  usePutStorageTarget,
  useStorageTarget,
} from '@/api/storageTarget'
import type { StorageTarget } from '@/api/types'
import { FormMessage } from '@/components/auth/Field'
import { ErrorState, PageFallback, Spinner } from '@/components/common'
import { SettingsSection } from '@/components/settings/SettingsParts'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { NativeSelect } from '@/components/ui/native-select'
import { absoluteTime } from '@/lib/time'
import { t } from '@/i18n'
import { tst } from '@/i18n/storageTarget'
import { useAdminPaths, useScope } from './TenantScope'
import { ownTenantOf } from '@/lib/access'

const PREFIX = /^[a-z0-9][a-z0-9-]{0,19}-?$/

const errorText = (e: unknown) =>
  e instanceof ApiError ? (tst.errors[e.code] ?? e.message) : e instanceof Error ? e.message : t.auth.failed

// An organisation's storage target (docs/api.md, "The tenant's storage target"), in its console under Storage: which
// of its GitHub installations its new spaces' repositories are made through, the prefix of their names, whether it
// works, and the earlier targets that spaces are still on.
export function OrgStorageTarget() {
  const scope = useScope()
  const own = ownTenantOf(useSession().data?.user)?.id ?? ''
  const tenant = scope ?? own
  const targets = useStorageTarget(tenant)
  if (targets.isPending) return <PageFallback />
  if (targets.isError)
    return (
      <ErrorState
        message={t.fmt.labelled(tst.loadFailed, errorText(targets.error))}
        onRetry={() => void targets.refetch()}
      />
    )
  const { target, old } = targets.data
  return (
    <div className="grid w-full max-w-3xl min-w-0 grid-cols-1 gap-8" data-slot="org-storage-target">
      <SettingsSection title={tst.title} description={tst.intro}>
        {target ? (
          <Current tenant={tenant} target={target} />
        ) : (
          <p className="text-sm text-muted-foreground">{tst.none}</p>
        )}
        <Choose tenant={tenant} target={target} />
      </SettingsSection>
      {[target, ...old].some((x) => (x?.leftovers ?? []).length > 0) && (
        <SettingsSection title={tst.leftovers} description={tst.leftoversHelp}>
          <ul className="grid grid-cols-1 gap-2" data-slot="target-leftovers">
            {[target, ...old].flatMap((x) =>
              (x?.leftovers ?? []).map((l) => (
                <li key={l.fullName} className="min-w-0 rounded-md border p-3 text-sm">
                  <span className="min-w-0 font-medium break-all">{l.fullName}</span>
                  <span className="ml-2 text-xs text-muted-foreground">{tst.leftoverRole[l.role] ?? l.role}</span>
                </li>
              )),
            )}
          </ul>
        </SettingsSection>
      )}
      {old.length > 0 && (
        <SettingsSection title={tst.old} description={tst.oldHelp}>
          <ul className="grid grid-cols-1 gap-2" data-slot="old-targets">
            {old.map((o) => (
              <li key={o.id} className="min-w-0 rounded-md border p-3" data-target={o.id}>
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  <span className="min-w-0 font-medium break-all">{o.owner}</span>
                  <StateBadge target={o} />
                </div>
                <p className="mt-1 text-xs text-muted-foreground">{tst.spaces(o.spaces)}</p>
              </li>
            ))}
          </ul>
        </SettingsSection>
      )}
    </div>
  )
}

function StateBadge({ target }: { target: StorageTarget }) {
  return (
    <Badge
      variant={target.state === 'broken' ? 'destructive' : target.state === 'ok' ? 'secondary' : 'outline'}
      data-state={target.state}
    >
      {tst.states[target.state]}
    </Badge>
  )
}

function reasonText(reason: string): string {
  return tst.reasons[reason] ?? tst.reasons.other
}

// The target in use: its organisation, state with the reason, the spaces made there, and the checks.
function Current({ tenant, target }: { tenant: string; target: StorageTarget }) {
  const check = useCheckStorageTarget(tenant)
  const [error, setError] = useState('')
  const [removing, setRemoving] = useState(false)
  const run = () => {
    setError('')
    check.mutate(undefined, {
      onError: (e) =>
        setError(e instanceof ApiError && e.status === 429 ? tst.tooSoon : `${tst.checkFailed}: ${errorText(e)}`),
    })
  }
  return (
    <div className="min-w-0 rounded-md border p-3" data-slot="current-target" data-state={target.state}>
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <span className="text-xs text-muted-foreground">{tst.owner}</span>
        <span className="min-w-0 font-medium break-all">{target.owner}</span>
        <StateBadge target={target} />
      </div>
      {target.state === 'broken' && (
        <p className="mt-2 flex items-start gap-1.5 text-sm text-destructive" role="alert">
          <CircleAlert aria-hidden="true" className="mt-0.5 size-4 shrink-0" />
          <span>{reasonText(target.reason)}</span>
        </p>
      )}
      {(target.warnings ?? []).map((w) => (
        <p key={w} className="mt-2 text-sm text-muted-foreground" data-slot="target-warning">
          {tst.warnings[w] ?? w}
        </p>
      ))}
      <p className="mt-1 text-xs text-muted-foreground">
        {target.prefix ? `${tst.prefix}: ${target.prefix} · ` : ''}
        {tst.spaces(target.spaces)} ·{' '}
        {target.checkedAt ? tst.checked(absoluteTime(target.checkedAt)) : tst.neverChecked}
      </p>
      <div className="mt-2 flex flex-wrap items-center gap-2">
        <Button type="button" variant="outline" size="sm" disabled={check.isPending} onClick={run}>
          {check.isPending ? <Spinner /> : <RefreshCw aria-hidden="true" />}
          {check.isPending ? tst.checking : tst.check}
        </Button>
        <Button type="button" variant="ghost" size="sm" className="text-destructive" onClick={() => setRemoving(true)}>
          <Trash2 aria-hidden="true" />
          {tst.remove}
        </Button>
      </div>
      <FormMessage>{error}</FormMessage>
      {removing && <Remove tenant={tenant} spaces={target.spaces} onClose={() => setRemoving(false)} />}
    </div>
  )
}

function Remove({ tenant, spaces, onClose }: { tenant: string; spaces: number; onClose: () => void }) {
  const del = useDeleteStorageTarget(tenant)
  const [error, setError] = useState('')
  const go = () => {
    setError('')
    del.mutate(undefined, {
      onSuccess: () => {
        onClose()
        toast.success(tst.removed)
      },
      onError: (e) => setError(`${tst.removeFailed}: ${errorText(e)}`),
    })
  }
  return (
    <AlertDialog open onOpenChange={(o) => !o && onClose()}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{tst.removeTitle}</AlertDialogTitle>
          <AlertDialogDescription>{tst.removeBody}</AlertDialogDescription>
        </AlertDialogHeader>
        {spaces > 0 && <p className="text-sm">{tst.inUse(spaces)}</p>}
        <FormMessage>{error}</FormMessage>
        <AlertDialogFooter>
          <AlertDialogCancel>{tst.cancel}</AlertDialogCancel>
          <AlertDialogAction
            variant="destructive"
            disabled={del.isPending || spaces > 0}
            onClick={(e) => {
              e.preventDefault()
              go()
            }}
          >
            {del.isPending && <Spinner />}
            {tst.removeConfirm}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  )
}

// The picker: the organisation's installations on GitHub organisations, and the prefix for the names of repositories
// made from now on. Choosing another installation than the one in use makes a new target (the old one stays while
// spaces are on it).
function Choose({ tenant, target }: { tenant: string; target: StorageTarget | null }) {
  const installs = useGitHubInstallations('org')
  const put = usePutStorageTarget(tenant)
  const { path } = useAdminPaths()
  const id = useId()
  const [pick, setPick] = useState<string>('')
  const [prefix, setPrefix] = useState(target?.prefix ?? '')
  const [error, setError] = useState('')
  const orgs = (installs.data?.items ?? []).filter((i) => i.accountType === 'Organization')
  const chosen = pick || (target ? String(target.installation) : '')
  const same = target !== null && chosen === String(target.installation)
  const bad = prefix !== '' && !PREFIX.test(prefix)
  const submit = (e: FormEvent) => {
    e.preventDefault()
    setError('')
    if (!chosen || bad) return
    put.mutate(
      { kind: 'github', installation: Number(chosen), prefix },
      {
        onSuccess: () => {
          setPick('')
          toast.success(tst.saved)
        },
        onError: (err) => setError(`${tst.saveFailed}: ${errorText(err)}`),
      },
    )
  }
  if (installs.isPending) return <PageFallback />
  if (installs.isError) return <FormMessage>{errorText(installs.error)}</FormMessage>
  if (orgs.length === 0)
    return (
      <p className="text-sm text-muted-foreground" data-slot="no-installations">
        {tst.noInstallations}{' '}
        <Link className="underline underline-offset-2" to={path('storage', 'github')}>
          {tst.goInstall}
        </Link>
      </p>
    )
  return (
    <form onSubmit={submit} className="grid min-w-0 gap-3" aria-label={tst.title}>
      <div className="grid gap-1.5">
        <Label htmlFor={`${id}-inst`}>{tst.installation}</Label>
        <NativeSelect id={`${id}-inst`} value={chosen} onChange={(e) => setPick(e.target.value)}>
          {!target && <option value="">{tst.installationPick}</option>}
          {orgs.map((i) => (
            <option key={i.id} value={i.id}>
              {i.account}
            </option>
          ))}
        </NativeSelect>
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor={`${id}-prefix`}>{tst.prefix}</Label>
        <Input
          id={`${id}-prefix`}
          value={prefix}
          maxLength={21}
          autoCapitalize="none"
          spellCheck={false}
          aria-invalid={bad || undefined}
          onChange={(e) => setPrefix(e.target.value)}
        />
        <p className="text-xs text-muted-foreground">{bad ? tst.prefixInvalid : tst.prefixHelp}</p>
      </div>
      <FormMessage>{error}</FormMessage>
      <div>
        <Button
          type="submit"
          disabled={put.isPending || !chosen || bad || (same && prefix === target?.prefix && target?.state === 'ok')}
        >
          {put.isPending && <Spinner />}
          {put.isPending ? tst.saving : target && !same ? tst.change : tst.save}
        </Button>
      </div>
    </form>
  )
}
