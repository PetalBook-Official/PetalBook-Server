import { createContext, useContext, useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { NotificationBell } from '@/components/notifications/NotificationBell'
import { topBarFrame } from './topBarStyles'
import { SidebarToggle } from './SidebarToggle'
import { FOLD_MAX, pickFold } from './topBarFold'

// The step the bar is on (topBarFold), for the menus that are drawn outside it: what the bar has folded away is in them.
const FoldContext = createContext(0)
export const useBarFold = () => useContext(FoldContext)

// The strip above every page: sidebar toggle on the left (only while the sidebar is hidden), the page's own
// title and actions beside it, and the bell of the notification centre at the end. The bar never runs over: it
// measures itself and folds its controls step by step (see topBarFold) until they fit, whatever the width of the page
// beside the sidebar and whatever the words in it.
export function TopBar({ children, actions }: { children?: ReactNode; actions?: ReactNode }) {
  const bar = useRef<HTMLElement>(null)
  const end = useRef<HTMLDivElement>(null)
  const [fold, setFold] = useState(0)

  useLayoutEffect(() => {
    const el = bar.current
    if (!el) return
    let shown = -1
    const fit = () => {
      const step = pickFold((s) => {
        el.dataset.fold = String(s)
        return el.scrollWidth <= el.clientWidth
      }, FOLD_MAX)
      el.dataset.fold = String(step)
      if (step !== shown) {
        shown = step
        setFold(step)
      }
    }
    fit()
    if (typeof ResizeObserver === 'undefined') return
    // The width of the page changing, or what is in the bar (a longer status, another language).
    let frame = 0
    const watch = new ResizeObserver(() => {
      cancelAnimationFrame(frame)
      frame = requestAnimationFrame(fit)
    })
    watch.observe(el)
    if (end.current) watch.observe(end.current)
    return () => {
      cancelAnimationFrame(frame)
      watch.disconnect()
    }
  }, [])

  return (
    <header ref={bar} data-fold="0" className={`@container/topbar ${topBarFrame}`}>
      <SidebarToggle where="topbar" />
      <div className="flex min-w-28 flex-1 items-center gap-2 fold-4:min-w-16">{children}</div>
      <div ref={end} className="flex shrink-0 items-center gap-1.5 fold-3:gap-1">
        <FoldContext.Provider value={fold}>{actions}</FoldContext.Provider>
        <NotificationBell />
      </div>
    </header>
  )
}
