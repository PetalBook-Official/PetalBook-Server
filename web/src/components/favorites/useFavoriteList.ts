import { useCallback, useMemo } from 'react'
import { toast } from 'sonner'
import { favoriteKey, useFavorites, useOrderFavorites, useRemoveFavorite } from '@/api/hooks'
import type { Favorite } from '@/api/types'
import { moved } from '@/lib/favorites'
import { useOrderedList } from '@/lib/useOrderedList'
import { t } from '@/i18n'

// What the favourites of the space (the sidebar's group and the home page's block) share: the list, moving one
// (by dragging or by the keyboard) and clearing one that is gone.
export function useFavoriteList(enabled = true) {
  const list = useFavorites(enabled)
  const order = useOrderFavorites()
  const remove = useRemoveFavorite()
  const items: Favorite[] = useMemo(() => list.data?.items ?? [], [list.data])
  const keys = useMemo(() => items.map(favoriteKey), [items])

  const reorder = useCallback(
    (from: number, to: number) => {
      const next = moved(items, from, to)
      if (!next) return
      order.mutate(next, { onError: () => void toast.error(t.fav.reorderFailed) })
    },
    [items, order],
  )
  const { moveBy, dragProps, keyProps } = useOrderedList(keys, reorder, 'application/x-petalbook-favorite')
  const clear = (f: Favorite) => remove.mutate(f, { onError: () => void toast.error(t.fav.failed) })

  return { list, items, moveBy, clear, dragProps, keyProps, busy: order.isPending }
}
