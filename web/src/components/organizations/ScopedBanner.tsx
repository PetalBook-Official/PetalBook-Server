import { useEffect, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { Building2, LogIn } from 'lucide-react'
import { toast } from 'sonner'
import { api } from '@/api/client'
import { applySession } from '@/api/hooks'
import { Button } from '@/components/ui/button'
import { flushAllSaves } from '@/editor/saveController'
import { signOutTo } from '@/lib/auth'
import { syncedPrefs } from '@/lib/syncedPrefs'
import { t } from '@/i18n'
import { torg } from '@/i18n/orgs'

// The bar of a session that is for one organization only (docs/api.md, "SSO onto an existing account"): its single
// sign-on signed the person in by their address's domain, so the rest of the account (its settings, its personal
// home, its other organizations) answers session_scoped. The bar says so and leads to the sign-in page that does not
// send them back through the organization (?local=1), where their own password or passkey opens the whole account.
// It sits where the view-as bar does (--viewas-h, index.css), above everything and in the safe area.
export function ScopedBanner({ org }: { org: string }) {
  const qc = useQueryClient()
  const [busy, setBusy] = useState(false)
  useEffect(() => {
    document.documentElement.dataset.scoped = ''
    return () => void delete document.documentElement.dataset.scoped
  }, [])

  const signInFully = async () => {
    setBusy(true)
    // What is typed goes to the server first, if it will take it within a few seconds.
    await Promise.race([flushAllSaves(), new Promise((r) => setTimeout(r, 4000))]).catch(() => undefined)
    try {
      await api.logout()
    } catch (e) {
      setBusy(false)
      toast.error(e instanceof Error ? e.message : t.auth.failed)
      return
    }
    void syncedPrefs()?.reset()
    // The app leaves for the sign-in page once the session is gone: this one.
    signOutTo('/login?local=1')
    applySession(qc, null)
  }

  return (
    <div
      role="region"
      aria-label={torg.scoped.region}
      data-slot="scoped-banner"
      className="fixed inset-x-0 top-0 z-50 flex h-(--viewas-h) items-center gap-2 bg-sky-700 pt-[env(safe-area-inset-top)] pr-[max(0.5rem,env(safe-area-inset-right))] pl-[max(0.75rem,env(safe-area-inset-left))] text-sm text-white shadow-sm dark:bg-sky-900"
    >
      <Building2 className="size-4 shrink-0" aria-hidden="true" />
      <p className="min-w-0 flex-1 truncate">
        <span className="font-medium">{torg.scoped.notice(org)}</span>
        <span className="max-sm:sr-only">
          <span aria-hidden="true"> </span>
          {torg.scoped.more}
        </span>
      </p>
      <Button
        type="button"
        variant="outline"
        size="sm"
        disabled={busy}
        onClick={() => void signInFully()}
        aria-label={torg.scoped.signInFully}
        className="h-9 shrink-0 border-white/40 bg-transparent text-white hover:bg-white/15 hover:text-white max-sm:size-10 max-sm:px-0 pointer-coarse:h-10 dark:border-white/30 dark:bg-transparent dark:hover:bg-white/15"
      >
        <LogIn aria-hidden="true" />
        <span className="max-sm:sr-only">{torg.scoped.signInFully}</span>
      </Button>
    </div>
  )
}
