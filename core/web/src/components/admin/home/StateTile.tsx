import type { ReactNode } from 'react'
import { CircleCheck, TriangleAlert } from 'lucide-react'
import { tc } from '@/i18n/console'

const td = tc.dashboard

export type TileState = 'attention' | 'ok' | 'plain'

// A block of the home that is either in trouble or fine. Trouble is never colour alone: an icon, the words "Needs
// action", the count as text, and a 4 px left border (it stays in forced-colours mode, where colours are replaced by
// the system's but a border keeps its width). A healthy one says "OK" with its own icon.
export function StateTile({
  title,
  state,
  count,
  slot,
  children,
  footer,
  asSection,
}: {
  title: string
  state: TileState
  // What is wrong, as text beside the title ("12", "99+").
  count?: string
  slot?: string
  children?: ReactNode
  footer?: ReactNode
  asSection?: boolean
}) {
  const Tag = asSection ? 'section' : 'div'
  return (
    <Tag
      data-slot={slot ?? 'state-tile'}
      data-state={state === 'plain' ? undefined : state}
      className={`flex min-w-0 flex-col gap-2 rounded-lg border border-l-4 bg-card p-3 break-words ${state === 'attention' ? 'border-l-destructive forced-colors:border-l-[CanvasText]' : 'border-l-border'}`}
    >
      <div className="flex min-w-0 flex-wrap items-start justify-between gap-x-3 gap-y-1">
        <h3 className="min-w-0 text-sm font-medium">{title}</h3>
        <p className="flex shrink-0 items-center gap-1.5 text-xs font-medium tabular-nums">
          {state === 'attention' ? (
            <>
              <TriangleAlert className="size-4 text-destructive" aria-hidden="true" />
              <span className="text-destructive">{td.attention.needsAction}</span>
              {count !== undefined && <span data-slot="tile-count">{count}</span>}
            </>
          ) : state === 'ok' ? (
            <>
              <CircleCheck className="size-4 text-muted-foreground" aria-hidden="true" />
              <span className="text-muted-foreground">{td.attention.ok}</span>
            </>
          ) : null}
        </p>
      </div>
      {children}
      {footer}
    </Tag>
  )
}
