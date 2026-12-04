import { useSyncExternalStore } from 'react'

// A pointer that hovers and is precise: a mouse or a trackpad. What needs to hover (the handle beside a block) is
// drawn only then; a touch screen gets the bar above the keyboard instead.
const query = '(hover: hover) and (pointer: fine)'

const media = () =>
  typeof window !== 'undefined' && typeof window.matchMedia === 'function' ? window.matchMedia(query) : null

function subscribe(onChange: () => void) {
  const mql = media()
  mql?.addEventListener('change', onChange)
  return () => mql?.removeEventListener('change', onChange)
}

export function useFinePointer() {
  return useSyncExternalStore(
    subscribe,
    () => media()?.matches ?? false,
    () => false,
  )
}
