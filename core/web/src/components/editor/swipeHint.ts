import { useEffect, type RefObject } from 'react'

// How someone is shown that a row of buttons can be swiped sideways, when there is no scrollbar to say so:
//
// - the buttons are spaced so that the last one in view is cut in half by the edge (beside the fade there): half a
//   button is something to pull on, where a row that happens to end between two buttons looks complete;
// - the first few times the row comes up, it slides a little way and back by itself, until the person has swiped
//   it once (remembered in this browser).

const BUTTON = 44
const MIN_GAP = 2
const PAD = 4

// The gap between `count` buttons of 44px in a row `width` wide (with 4px of padding at its start) that leaves the
// last visible one half in view; null when they all fit, or nothing is known of the width.
export function peekGap(width: number, count: number): number | null {
  if (!(width > 0)) return null
  const fit = Math.floor((width - PAD + MIN_GAP) / (BUTTON + MIN_GAP))
  if (count <= fit || fit < 2) return null
  // `fit - 1` whole buttons and half of the next.
  return (width - PAD - BUTTON / 2) / (fit - 1) - BUTTON
}

export const SWIPE_HINT_KEY = 'pb.bar.swipe'
// How many times the row moves by itself at most.
const NUDGES = 3
const read = (): string | null => {
  try {
    return localStorage.getItem(SWIPE_HINT_KEY)
  } catch {
    // (Nothing can be remembered: not shown at all, or it would be shown every time.)
    return 'done'
  }
}
const write = (v: string) => {
  try {
    localStorage.setItem(SWIPE_HINT_KEY, v)
  } catch {
    // Not stored.
  }
}

export function useSwipeHint(ref: RefObject<HTMLElement | null>) {
  useEffect(() => {
    const el = ref.current
    if (!el) return
    const space = () => {
      const gap = peekGap(el.clientWidth, el.children.length)
      el.style.columnGap = gap === null ? '' : `${gap}px`
    }
    space()
    const ro = typeof ResizeObserver === 'undefined' ? null : new ResizeObserver(space)
    ro?.observe(el)

    // A finger moved on the row: the person knows.
    const swiped = () => write('done')
    el.addEventListener('touchmove', swiped, { passive: true, once: true })

    const timers: ReturnType<typeof setTimeout>[] = []
    const seen = read()
    const still = typeof matchMedia === 'function' && matchMedia('(prefers-reduced-motion: reduce)').matches
    if (seen !== 'done' && !still) {
      const shown = Number(seen) || 0
      timers.push(
        setTimeout(() => {
          if (typeof el.scrollTo !== 'function') return
          if (el.scrollWidth - el.clientWidth < 8 || el.scrollLeft > 0) return
          write(shown + 1 >= NUDGES ? 'done' : String(shown + 1))
          el.scrollTo({ left: Math.min(72, el.scrollWidth - el.clientWidth), behavior: 'smooth' })
          timers.push(setTimeout(() => el.scrollTo({ left: 0, behavior: 'smooth' }), 650))
        }, 500),
      )
    }
    return () => {
      ro?.disconnect()
      el.removeEventListener('touchmove', swiped)
      timers.forEach(clearTimeout)
    }
  }, [ref])
}
