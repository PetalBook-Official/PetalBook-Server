import { Pin } from 'lucide-react'
import { t } from '@/i18n'

// The mark of a page that is pinned in its folder: the state, not a button (the menu pins and unpins).
export function PinMark({ className = '' }: { className?: string }) {
  return (
    <span
      data-slot="pin-mark"
      role="img"
      aria-label={t.pins.mark}
      title={t.pins.mark}
      className={`inline-flex shrink-0 ${className}`}
    >
      <Pin aria-hidden="true" className="size-3 fill-current/20 text-muted-foreground" />
    </span>
  )
}
