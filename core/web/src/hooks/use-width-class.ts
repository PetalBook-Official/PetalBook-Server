import { useSyncExternalStore } from 'react'
import { PHONE_MAX, TABLET_MAX, widthClass, type WidthClass } from '@/lib/sidebarMemory'

// The viewport's width class (phone, tablet, desktop): for what depends on the screen itself, as the sidebar's
// starting state does. What lives inside the page is decided by the width of its own container, not by this.
const queries = [`(max-width: ${PHONE_MAX}px)`, `(max-width: ${TABLET_MAX}px)`]

function subscribe(onChange: () => void) {
  const lists = queries.map((q) => window.matchMedia(q))
  lists.forEach((l) => l.addEventListener('change', onChange))
  return () => lists.forEach((l) => l.removeEventListener('change', onChange))
}

export function useWidthClass(): WidthClass {
  return useSyncExternalStore(
    subscribe,
    () => widthClass(window.innerWidth),
    () => 'desktop',
  )
}
