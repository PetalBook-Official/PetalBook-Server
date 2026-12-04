import { useMemo } from 'react'
import { toast } from 'sonner'
import { ApiError } from '@/api/client'
import { useOrderPins } from '@/api/hooks'
import type { FolderPins, PageSummary } from '@/api/types'
import { movedAt, useOrderedList } from '@/lib/useOrderedList'
import { t } from '@/i18n'

// What a folder's pinned section needs to put its pages in order: moving one by a place (the buttons, Alt+arrows) or
// onto another (dragging) sends the new order, based on the rev of the pins that were shown. When somebody changed
// the pins in the meantime (409 `conflict`, which says how they are now) the same move is made once more on the
// pins as they are; if it no longer makes sense there (the page is gone, or the place) the person is told.
export function usePinList(folder: string, pinned: readonly PageSummary[], rev: string) {
  const order = useOrderPins()
  const ids = useMemo(() => pinned.map((p) => p.id), [pinned])

  const fail = () => void toast.error(t.pins.reorderFailed)
  const reorder = (from: number, to: number) => {
    const next = movedAt(ids, from, to)
    if (!next) return
    const id = ids[from]
    const target = ids[to]
    order.mutate(
      { folder, baseRev: rev, pins: next },
      {
        onError: (e) => {
          const current =
            e instanceof ApiError && e.code === 'conflict' ? (e.body as { current?: FolderPins })?.current : undefined
          const again = current && movedAt(current.pins, current.pins.indexOf(id), current.pins.indexOf(target))
          if (!current || !again) return fail()
          order.mutate({ folder, baseRev: current.rev, pins: again }, { onError: fail })
        },
      },
    )
  }
  const list = useOrderedList(ids, reorder, 'application/x-petalbook-pin')
  return { ...list, busy: order.isPending }
}
