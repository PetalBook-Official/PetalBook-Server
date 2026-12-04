import { useState, type ReactNode } from 'react'
import { KeyRound, Lock, ShieldAlert } from 'lucide-react'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { useLocation } from 'react-router'
import { api, ApiError } from '@/api/client'
import { addressFor } from '@/lib/orgAddress'
import { getCredential, passkeyFailure, passkeysSupported } from '@/lib/webauthn'
import { t } from '@/i18n'
import { cn } from 'cn'
import type { Place } from './TenantProvider'

// The verification an organization asks of a session before it is entered (docs/api.md, "Security rules per
// organisation"): its single sign-on, or a passkey, taken in the session the person already has. Their personal
// home and their other organizations go on as they were, and the step says so. It is shown two ways: as a dialog
// when the person chooses a locked organization in the switcher (VerifyDialog), and in place of the pages when the
// organization they are in asks (VerifyGate).

// Leaving the app for the provider: a navigation, which a test replaces.
export const leave = { to: (url: string) => window.location.assign(url) }

const titleOf = (place: Place): string => {
  switch (place.verify?.code) {
    case 'passkey_required':
      return t.tenantVerify.passkeyTitle(place.name)
    case 'session_expired_for_tenant':
      return t.tenantVerify.expiredTitle(place.name)
    case 'tenant_disabled':
      return t.tenantVerify.disabledTitle(place.name)
    default:
      return t.tenantVerify.ssoTitle(place.name)
  }
}

// What the step says under its title: that nothing else is affected, or, when no step can be taken here, what is.
const helpOf = (place: Place): string => {
  const v = place.verify
  if (v?.code === 'tenant_disabled') return t.tenantVerify.disabledHelp
  if (!v || v.methods.length === 0) return t.tenantVerify.signInAgain
  return t.tenantVerify.unaffected
}

interface Steps {
  busy: boolean
  error: string | null
  // The person has no passkey to present: the step offers the way to their security settings.
  noPasskey: boolean
  sso: (() => void) | null
  passkey: (() => void) | null
  // Emergency entry, for an emergency account of the organization (a separate request from the verification).
  emergency: (() => void) | null
}

// The ways this session can verify itself for the place. `ret` is where the single sign-on comes back to;
// `verified` runs once a passkey was taken.
function useSteps(place: Place, ret: string, verified: () => void | Promise<void>): Steps {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [noPasskey, setNoPasskey] = useState(false)
  const v = place.verify
  const said = (e: unknown) => (e instanceof ApiError ? e.message : t.tenantVerify.failed)
  const sso =
    v?.methods.includes('sso') && v.start
      ? () => {
          setBusy(true)
          setError(null)
          // The server is told where the session is going, so that the way back (a plain page load) lands there.
          api
            .setSessionTenant(place.id)
            .catch(() => undefined)
            .then(() => api.verifyStart(v.start!, place.id, ret))
            .then(({ url }) => leave.to(url))
            .catch((e: unknown) => {
              setError(said(e))
              setBusy(false)
            })
        }
      : null
  const passkey = v?.methods.includes('passkey')
    ? () => {
        if (!passkeysSupported()) {
          setError(t.tenantVerify.passkeyUnsupported)
          return
        }
        setBusy(true)
        setError(null)
        setNoPasskey(false)
        void (async () => {
          try {
            const { ceremony, options } = await api.verifyPasskeyBegin(place.id)
            const credential = await getCredential(options as Record<string, unknown>)
            await api.verifyPasskeyFinish(ceremony, credential)
            await verified()
          } catch (e) {
            if (e instanceof ApiError && e.code === 'no_passkey') setNoPasskey(true)
            else if (e instanceof ApiError) setError(e.message)
            else if (passkeyFailure(e) !== 'cancelled') setError(t.tenantVerify.failed)
          } finally {
            setBusy(false)
          }
        })()
      }
    : null
  // The emergency way in: password already given in this session, and a passkey for this request only. It is its own
  // call: presenting a passkey for the verification never becomes it.
  const emergency = v?.emergency
    ? () => {
        if (!passkeysSupported()) {
          setError(t.tenantVerify.passkeyUnsupported)
          return
        }
        setBusy(true)
        setError(null)
        setNoPasskey(false)
        void (async () => {
          try {
            const { ceremony, options } = await api.emergencyBegin(place.id)
            const credential = await getCredential(options as Record<string, unknown>)
            await api.emergencyFinish(ceremony, credential)
            await verified()
          } catch (e) {
            if (e instanceof ApiError) setError(e.message)
            else if (passkeyFailure(e) !== 'cancelled') setError(t.tenantVerify.failed)
          } finally {
            setBusy(false)
          }
        })()
      }
    : null
  return { busy, error, noPasskey, sso, passkey, emergency }
}

// The buttons that take a step: the single sign-on first (the way on, on the right), a passkey beside it.
function Ways({ place, steps }: { place: Place; steps: Steps }) {
  const provider = place.verify?.provider
  return (
    <>
      {steps.passkey && (
        <Button
          type="button"
          variant={steps.sso ? 'outline' : 'default'}
          className="h-11 sm:h-10"
          disabled={steps.busy}
          onClick={steps.passkey}
        >
          <KeyRound className="size-4" />
          {t.tenantVerify.usePasskey}
        </Button>
      )}
      {steps.sso && (
        <Button type="button" className="h-11 sm:h-10" disabled={steps.busy} onClick={steps.sso}>
          {provider ? t.tenantVerify.continueWith(provider) : t.tenantVerify.continueSSO}
        </Button>
      )}
    </>
  )
}

// Emergency access, apart from the verification: what it is and what it costs, then the button.
function Emergency({ place, steps }: { place: Place; steps: Steps }) {
  // An emergency account whose session was not signed in with the password: one line that says what to do.
  if (!steps.emergency && place.verify?.emergencyPassword)
    return (
      <p className="text-sm text-muted-foreground" data-slot="emergency-password">
        {t.tenantVerify.emergencyPassword}
      </p>
    )
  if (!steps.emergency) return null
  return (
    <section
      aria-labelledby="emergency-access"
      data-slot="emergency-access"
      className="flex min-w-0 flex-col gap-2 rounded-lg border border-dashed p-3"
    >
      <h2 id="emergency-access" className="flex items-center gap-2 text-sm font-medium">
        <ShieldAlert className="size-4 shrink-0" aria-hidden />
        {t.tenantVerify.emergencyTitle}
      </h2>
      <p className="text-sm text-muted-foreground">{t.tenantVerify.emergencyHelp}</p>
      <Button
        type="button"
        variant="outline"
        className="h-11 sm:h-10 sm:self-start"
        disabled={steps.busy}
        onClick={steps.emergency}
      >
        {t.tenantVerify.useEmergency}
      </Button>
    </section>
  )
}

function Notes({ steps, toSecurity }: { steps: Steps; toSecurity: () => void }) {
  return (
    <>
      {steps.error && (
        <p role="alert" className="text-sm text-destructive">
          {steps.error}
        </p>
      )}
      {steps.noPasskey && (
        <p role="alert" className="text-sm">
          {t.tenantVerify.noPasskey}{' '}
          <button type="button" className="underline underline-offset-2" onClick={toSecurity}>
            {t.tenantVerify.openSecurity}
          </button>
        </p>
      )}
    </>
  )
}

// The step as a dialog, over the organization the person is still in: Cancel on the left, the way on on the right.
export function VerifyDialog({
  place,
  onClose,
  onVerified,
  toSecurity,
}: {
  place: Place
  onClose: () => void
  onVerified: () => void | Promise<void>
  toSecurity: () => void
}) {
  // The single sign-on comes back to the organization's own address.
  const steps = useSteps(place, addressFor(place.slug, '/'), onVerified)
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent showCloseButton={false} className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle className="break-words">{titleOf(place)}</DialogTitle>
          <DialogDescription>{helpOf(place)}</DialogDescription>
        </DialogHeader>
        <Notes steps={steps} toSecurity={toSecurity} />
        <Emergency place={place} steps={steps} />
        {/* Three ways to go on do not fit in a row of a dialog this wide: they stand one under another, the way on
            first, Cancel last. Two stay side by side, Cancel on the left. */}
        <DialogFooter className={cn(steps.passkey && steps.sso ? 'sm:flex-col-reverse' : 'sm:flex-wrap')}>
          <Button
            type="button"
            variant="outline"
            className={cn('h-11 sm:h-10', !(steps.passkey && steps.sso) && 'sm:mr-auto')}
            onClick={onClose}
          >
            {t.tenantVerify.cancel}
          </Button>
          <Ways place={place} steps={steps} />
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// The step in place of the pages: the organization the tab is in asks, and nothing of it is shown until it is taken.
// The way out is the personal home, which asks nothing.
export function VerifyGate({
  place,
  onVerified,
  onHome,
  toSecurity,
  children,
}: {
  place: Place
  onVerified: () => void | Promise<void>
  onHome: () => void
  toSecurity: () => void
  children?: ReactNode
}) {
  // Where the person was going: this address, with the organization on it, so that the single sign-on comes back to it.
  const { pathname, search } = useLocation()
  const steps = useSteps(place, addressFor(place.slug, pathname + search), onVerified)
  return (
    <main className="flex min-h-dvh w-full items-center justify-center px-4 py-10" data-slot="tenant-verify">
      <div className="flex w-full max-w-md min-w-0 flex-col gap-4 rounded-xl border bg-card p-6">
        <Lock className="size-6 text-muted-foreground" aria-hidden />
        <h1 className="text-lg font-semibold break-words">{titleOf(place)}</h1>
        <p className="text-sm text-muted-foreground">{helpOf(place)}</p>
        <Notes steps={steps} toSecurity={toSecurity} />
        <div
          className={cn(
            'flex flex-col-reverse gap-2',
            steps.passkey && steps.sso ? '' : 'sm:flex-row sm:flex-wrap sm:justify-end',
          )}
        >
          <Button
            type="button"
            variant="outline"
            className={cn('h-11 sm:h-10', !(steps.passkey && steps.sso) && 'sm:mr-auto')}
            onClick={onHome}
          >
            {t.tenantVerify.goHome}
          </Button>
          <Ways place={place} steps={steps} />
        </div>
        <Emergency place={place} steps={steps} />
        {children}
      </div>
    </main>
  )
}
