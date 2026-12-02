import { createContext, useContext, useEffect, useMemo, useSyncExternalStore, type ReactNode } from 'react'

// The width of the main column, the page beside the sidebar. What the page shows inside it is decided by this width
// (a container query in CSS; here for what is decided in code, such as which rows a list is made of), not by the
// width of the screen, which on a tablet with the sidebar open is wider than the room the page has.
export class MainWidth {
  width = Infinity
  private listeners = new Set<() => void>()
  subscribe = (fn: () => void) => {
    this.listeners.add(fn)
    return () => void this.listeners.delete(fn)
  }
  set(width: number) {
    if (width === this.width) return
    this.width = width
    this.listeners.forEach((fn) => fn())
  }
}

// Without a provider (a page on its own, a test) the room is not known and is taken as wide.
const Context = createContext(new MainWidth())

/** Measures `el` (the main column) and tells what is below it. */
export function MainWidthProvider({ el, children }: { el: HTMLElement | null; children: ReactNode }) {
  const store = useMemo(() => new MainWidth(), [])
  useEffect(() => {
    if (!el || typeof ResizeObserver === 'undefined') return
    const read = () => store.set(el.clientWidth || Infinity)
    read()
    const watch = new ResizeObserver(read)
    watch.observe(el)
    return () => watch.disconnect()
  }, [el, store])
  return <Context.Provider value={store}>{children}</Context.Provider>
}

/** Whether the main column is narrower than `px` (false while its width is not known). */
export function useMainBelow(px: number): boolean {
  const store = useContext(Context)
  return useSyncExternalStore(
    store.subscribe,
    () => store.width < px,
    () => false,
  )
}
