import { useEffect } from 'react'
import { ShieldAlert } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { absoluteTime } from '@/lib/time'
import { t } from '@/i18n'

// The bar of a session that holds an organization's emergency proof (docs/api.md, "Emergency accounts"): only that
// organization's administration is open, until the time it says (the hour does not slide). It leads out to the
// personal home. It sits where the view-as bar does (--viewas-h, index.css), above everything and in the safe area.
export function EmergencyBanner({ org, until, onLeave }: { org: string; until: string; onLeave: () => void }) {
  useEffect(() => {
    document.documentElement.dataset.scoped = ''
    return () => void delete document.documentElement.dataset.scoped
  }, [])
  return (
    <div
      role="region"
      aria-label={t.emergency.region}
      data-slot="emergency-banner"
      className="fixed inset-x-0 top-0 z-50 flex h-(--viewas-h) items-center gap-2 bg-amber-700 pt-[env(safe-area-inset-top)] pr-[max(0.5rem,env(safe-area-inset-right))] pl-[max(0.75rem,env(safe-area-inset-left))] text-sm text-white shadow-sm dark:bg-amber-900"
    >
      <ShieldAlert className="size-4 shrink-0" aria-hidden="true" />
      <p className="min-w-0 flex-1 truncate">
        <span className="font-medium">{t.emergency.notice(org, absoluteTime(until))}</span>
        <span className="max-sm:sr-only">
          <span aria-hidden="true"> </span>
          {t.emergency.more}
        </span>
      </p>
      <Button
        type="button"
        variant="outline"
        size="sm"
        onClick={onLeave}
        className="h-9 shrink-0 border-white/40 bg-transparent text-white hover:bg-white/15 hover:text-white pointer-coarse:h-10 dark:border-white/30 dark:bg-transparent dark:hover:bg-white/15"
      >
        {t.emergency.leave}
      </Button>
    </div>
  )
}
