import { useRef } from 'react'

// What an ordered list of rows shares: moving a row by one place (the up and down buttons), dragging one onto another,
// and Alt+Up / Alt+Down on a focused row. The list does not move anything itself: `onMove` is given the places (the
// row's index now, and where it is to be), and the caller decides what that means (a request, usually).
//
// `mime` names what is dragged, so that a row of one list is not taken for a row of another.
export function useOrderedList(keys: readonly string[], onMove: (from: number, to: number) => void, mime: string) {
  const drag = useRef<string | null>(null)

  const moveBy = (key: string, delta: number) => {
    const i = keys.indexOf(key)
    if (i >= 0) onMove(i, i + delta)
  }
  const dropOn = (key: string) => {
    const from = drag.current
    drag.current = null
    if (!from || from === key) return
    onMove(keys.indexOf(from), keys.indexOf(key))
  }

  // Attributes that make a row draggable and a place to drop.
  const dragProps = (key: string) => ({
    draggable: true,
    onDragStart: (e: React.DragEvent) => {
      drag.current = key
      e.dataTransfer.effectAllowed = 'move'
      e.dataTransfer.setData(mime, key)
    },
    onDragOver: (e: React.DragEvent) => {
      if (drag.current && drag.current !== key) e.preventDefault()
    },
    onDrop: (e: React.DragEvent) => {
      if (!drag.current) return
      e.preventDefault()
      dropOn(key)
    },
    onDragEnd: () => (drag.current = null),
  })

  // Alt+Up and Alt+Down on a row move it, for people who do not drag.
  const keyProps = (key: string) => ({
    onKeyDown: (e: React.KeyboardEvent) => {
      if (!e.altKey || e.metaKey || e.ctrlKey || e.shiftKey || (e.key !== 'ArrowUp' && e.key !== 'ArrowDown')) return
      e.preventDefault()
      moveBy(key, e.key === 'ArrowUp' ? -1 : 1)
    },
  })

  return { moveBy, dragProps, keyProps }
}

// The list with the item at `from` moved to where `to` is (both indices): a new list, or null when nothing would move.
export function movedAt<T>(items: readonly T[], from: number, to: number): T[] | null {
  if (from === to || from < 0 || to < 0 || from >= items.length || to >= items.length) return null
  const next = [...items]
  const [item] = next.splice(from, 1)
  next.splice(to, 0, item)
  return next
}
