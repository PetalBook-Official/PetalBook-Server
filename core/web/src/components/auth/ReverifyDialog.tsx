import { useEffect, useRef, useState, type FormEvent } from 'react'
import { KeyRound, Mail } from 'lucide-react'
import { api, ApiError, setReverifyHost } from '@/api/client'
import type { ReverifyOffer } from '@/api/types'
import { Field, FormMessage } from '@/components/auth/Field'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { getCredential, passkeyFailure, passkeysSupported } from '@/lib/webauthn'
import { t } from '@/i18n'
import { tr } from '@/i18n/reverify'

// The step that asks a signed-in person to verify themselves again before a high-risk action (docs/api.md,
// "Re-verification for high-risk actions"). One dialog for every such action: the app registers it as the host of the
// API client (ReverifyHost), so a request the server answers `reverify_required` waits here, and is made again by
// itself once the person verified, with no reload and what they typed kept. It offers the ways the person has:
// a passkey first, then the password, then a code mailed to a verified address, and, for someone whose way in is a
// provider, signing in again.

// Leaving the app to sign in again: a navigation, which a test replaces.
export const reverifyLeave = { to: (url: string) => window.location.assign(url) }

// The clock, once a second while a deadline is still ahead (a cool-down, the wait before a new code), else still.
function useNow(...deadlines: number[]): number {
  const [now, setNow] = useState(0)
  const latest = Math.max(0, ...deadlines)
  useEffect(() => {
    if (latest <= 0) return
    const tick = () => setNow(Date.now())
    tick()
    const id = setInterval(() => {
      tick()
      if (Date.now() >= latest) clearInterval(id)
    }, 1000)
    return () => clearInterval(id)
  }, [latest])
  return now
}

// How long before a new code may be asked for from this dialog (the server allows five an hour).
const RESEND_AFTER_MS = 30_000
const touch = 'h-11 sm:h-10'
const field = 'h-11 sm:h-9'

const here = () => `${window.location.pathname}${window.location.search}${window.location.hash}`

export function ReverifyDialog({
  offer,
  onVerified,
  onCancel,
}: {
  offer: ReverifyOffer
  onVerified: () => void
  onCancel: () => void
}) {
  const has = (m: ReverifyOffer['methods'][number]) => offer.methods.includes(m)
  const [step, setStep] = useState<'choose' | 'code'>('choose')
  const [busy, setBusy] = useState<'passkey' | 'password' | 'send' | 'code' | 'leave' | null>(null)
  const [error, setError] = useState('')
  const [password, setPassword] = useState('')
  const [code, setCode] = useState('')
  const [sentTo, setSentTo] = useState('')
  // When a refusal for trying too much ends, and when another code may be asked for.
  const [coolUntil, setCoolUntil] = useState(0)
  const [resendAt, setResendAt] = useState(0)
  const now = useNow(coolUntil, resendAt)
  const cooling = coolUntil > now
  const failed = (e: unknown, wrong: string): string => {
    if (e instanceof ApiError && e.code === 'rate_limited') {
      setCoolUntil(Date.now() + (e.retryAfter ?? 60) * 1000)
      return ''
    }
    if (e instanceof ApiError) return e.code === 'reverify_failed' ? wrong : e.message
    return tr.failed
  }

  const presentPasskey = async () => {
    if (busy) return
    if (!passkeysSupported()) return setError(tr.passkeyUnsupported)
    setBusy('passkey')
    setError('')
    try {
      const { ceremony, options } = await api.reverifyPasskeyBegin()
      const credential = await getCredential(options)
      await api.reverifyPasskeyFinish(ceremony, credential)
      return onVerified()
    } catch (e) {
      if (e instanceof ApiError) setError(failed(e, tr.passkeyFailed))
      else setError(passkeyFailure(e) === 'cancelled' ? tr.passkeyCancelled : tr.passkeyFailed)
    }
    setBusy(null)
  }

  const submitPassword = async (e: FormEvent) => {
    e.preventDefault()
    if (busy || !password || cooling) return
    setBusy('password')
    setError('')
    try {
      await api.reverifyPassword(password)
      return onVerified()
    } catch (err) {
      setError(failed(err, tr.wrongPassword))
      setPassword('')
    }
    setBusy(null)
  }

  const sendCode = async () => {
    if (busy || cooling) return
    setBusy('send')
    setError('')
    try {
      const r = await api.reverifyEmailBegin()
      setSentTo(r.address)
      setCode('')
      setResendAt(Date.now() + RESEND_AFTER_MS)
      setStep('code')
    } catch (e) {
      setError(failed(e, tr.failed))
    }
    setBusy(null)
  }

  const submitCode = async (e: FormEvent) => {
    e.preventDefault()
    if (busy || code.length !== 6 || cooling) return
    setBusy('code')
    setError('')
    try {
      await api.reverifyEmailFinish(code)
      return onVerified()
    } catch (err) {
      setError(failed(err, tr.wrongCode))
      setCode('')
    }
    setBusy(null)
  }

  // Signing in again: through a linked provider, or, with none, from the sign-in page.
  const signInAgain = async (start?: string) => {
    if (busy) return
    setBusy('leave')
    const back = encodeURIComponent(here())
    if (start) return reverifyLeave.to(`/api${start.replace(/^\/api/, '')}?return=${back}`)
    try {
      await api.logout()
    } catch {
      // Whatever happens, the sign-in page is where this goes.
    }
    reverifyLeave.to(`/login?return=${back}`)
  }

  const wait = cooling ? t.auth.wait(Math.max(1, Math.ceil((coolUntil - now) / 1000))) : ''
  const resendIn = resendAt > now ? t.auth.wait(Math.max(1, Math.ceil((resendAt - now) / 1000))) : ''
  const message = cooling ? tr.wait(wait) : error
  const providers = has('signin') ? offer.signin : []
  const signInOnly = has('signin') && offer.methods.length === 1

  return (
    <Dialog open onOpenChange={(open) => !open && onCancel()}>
      <DialogContent sheet data-testid="reverify-dialog" aria-describedby="reverify-help">
        <DialogHeader>
          <DialogTitle>{tr.title}</DialogTitle>
          <DialogDescription id="reverify-help">{tr.help}</DialogDescription>
        </DialogHeader>
        <div className="grid gap-4">
          {step === 'choose' ? (
            <>
              {has('passkey') && (
                <Button
                  type="button"
                  className={`${touch} w-full`}
                  disabled={busy !== null}
                  onClick={() => void presentPasskey()}
                >
                  <KeyRound aria-hidden="true" />
                  {busy === 'passkey' ? tr.passkeyWorking : tr.passkey}
                </Button>
              )}
              {has('password') && (
                <>
                  {has('passkey') && <Divider />}
                  <form className="grid gap-3" onSubmit={(e) => void submitPassword(e)}>
                    <Field
                      label={tr.passwordLabel}
                      help={tr.passwordHelp}
                      type="password"
                      name="password"
                      autoComplete="current-password"
                      autoFocus={!has('passkey')}
                      className={field}
                      value={password}
                      onChange={(e) => setPassword(e.target.value)}
                    />
                    <Button type="submit" className={touch} disabled={busy !== null || !password || cooling}>
                      {busy === 'password' ? tr.verifying : tr.passwordSubmit}
                    </Button>
                  </form>
                </>
              )}
              {has('email') && (
                <>
                  {(has('passkey') || has('password')) && <Divider />}
                  <Button
                    type="button"
                    variant="outline"
                    className={`${touch} w-full`}
                    disabled={busy !== null || cooling}
                    onClick={() => void sendCode()}
                  >
                    <Mail aria-hidden="true" />
                    {busy === 'send' ? tr.emailSending : tr.emailMe}
                  </Button>
                </>
              )}
              {has('signin') && (
                <>
                  {offer.methods.length > 1 && <Divider />}
                  <div className="grid gap-2">
                    {signInOnly && <p className="text-sm text-muted-foreground">{tr.signInOnly}</p>}
                    {providers.length > 0 ? (
                      providers.map((p) => (
                        <Button
                          key={p.slug || p.start}
                          type="button"
                          variant={signInOnly ? 'default' : 'outline'}
                          className={`${touch} w-full`}
                          disabled={busy !== null}
                          onClick={() => void signInAgain(p.start)}
                        >
                          {tr.signInWith(p.name)}
                        </Button>
                      ))
                    ) : (
                      <Button
                        type="button"
                        variant={signInOnly ? 'default' : 'outline'}
                        className={`${touch} w-full`}
                        disabled={busy !== null}
                        onClick={() => void signInAgain()}
                      >
                        {tr.signInAgain}
                      </Button>
                    )}
                    <p className="text-xs text-muted-foreground">{tr.signInHelp}</p>
                  </div>
                </>
              )}
            </>
          ) : (
            <form className="grid gap-3" onSubmit={(e) => void submitCode(e)}>
              <p className="text-sm" role="status">
                {tr.emailSent(sentTo)}
              </p>
              <Field
                label={tr.codeLabel}
                help={tr.codeHelp}
                name="code"
                inputMode="numeric"
                autoComplete="one-time-code"
                pattern="[0-9]*"
                maxLength={6}
                autoFocus
                className={`${field} tracking-widest tabular-nums`}
                value={code}
                onChange={(e) => setCode(e.target.value.replace(/\D/g, '').slice(0, 6))}
              />
              <Button type="submit" className={touch} disabled={busy !== null || code.length !== 6 || cooling}>
                {busy === 'code' ? tr.verifying : tr.codeSubmit}
              </Button>
              <div className="flex flex-wrap gap-2">
                <Button
                  type="button"
                  variant="outline"
                  className={`${touch} flex-1`}
                  disabled={busy !== null || resendAt > now || cooling}
                  onClick={() => void sendCode()}
                >
                  {resendAt > now ? tr.resendIn(resendIn) : tr.resend}
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  className={`${touch} flex-1`}
                  disabled={busy !== null}
                  onClick={() => {
                    setStep('choose')
                    setError('')
                  }}
                >
                  {tr.otherWays}
                </Button>
              </div>
            </form>
          )}
          <FormMessage>{message}</FormMessage>
        </div>
        <DialogFooter>
          <Button type="button" variant="outline" className={touch} onClick={onCancel}>
            {tr.cancel}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function Divider() {
  return (
    <div className="flex items-center gap-3 text-xs text-muted-foreground" aria-hidden="true">
      <span className="h-px flex-1 bg-border" />
      {tr.or}
      <span className="h-px flex-1 bg-border" />
    </div>
  )
}

// The host the app mounts once: it registers the dialog with the API client, shows it while a request waits, and
// answers every request that arrives meanwhile with the same outcome.
export function ReverifyHost() {
  const [offer, setOffer] = useState<ReverifyOffer | null>(null)
  const waiting = useRef<{ promise: Promise<boolean>; resolve: (ok: boolean) => void } | null>(null)
  useEffect(
    () =>
      setReverifyHost((o) => {
        if (waiting.current) return waiting.current.promise
        let resolve: (ok: boolean) => void = () => undefined
        const promise = new Promise<boolean>((r) => (resolve = r))
        waiting.current = { promise, resolve }
        setOffer(o)
        return promise
      }),
    [],
  )
  const finish = (ok: boolean) => {
    const w = waiting.current
    waiting.current = null
    setOffer(null)
    w?.resolve(ok)
  }
  return offer ? <ReverifyDialog offer={offer} onVerified={() => finish(true)} onCancel={() => finish(false)} /> : null
}
