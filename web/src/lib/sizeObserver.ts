// One ResizeObserver for every element that wants to know its size changed (each row of a long list watches its own
// line): a list of hundreds of rows makes one observer, not hundreds, and a change of width is delivered to all of them
// in one callback. Each element has one listener; observing it again replaces that listener.

type Listener = () => void

const listeners = new Map<Element, Listener>()
let observer: ResizeObserver | null = null

/** Calls `listener` whenever `el` changes size (and once soon after it starts being observed). Returns the function
 *  that stops it. Without ResizeObserver (old engines, jsdom) nothing is observed. */
export function observeSize(el: Element, listener: Listener): () => void {
  if (typeof ResizeObserver === 'undefined') return () => {}
  observer ??= new ResizeObserver((entries) => {
    // Several of the entries may belong to one listener (a row watches two elements): each runs once.
    const due = new Set<Listener>()
    for (const e of entries) {
      const l = listeners.get(e.target)
      if (l) due.add(l)
    }
    for (const l of due) l()
  })
  listeners.set(el, listener)
  observer.observe(el)
  return () => {
    if (listeners.get(el) !== listener) return
    listeners.delete(el)
    observer?.unobserve(el)
  }
}

/** How many elements are observed now (for tests). */
export const observedCount = () => listeners.size
