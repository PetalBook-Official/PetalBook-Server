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
  const title = useRef<HTMLDivElement>(null)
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
    // The width of the page changing, or what is in the bar (a longer status, another language, a title that cannot
    // shrink): the bar, its actions, the title area and what is in it (which may grow while the area itself does not).
    let frame = 0
    const refit = () => {
      cancelAnimationFrame(frame)
      frame = requestAnimationFrame(fit)
    }
    const watch = new ResizeObserver(refit)
    watch.observe(el)
    if (end.current) watch.observe(end.current)
    const head = title.current
    const watchTitle = () => {
      if (!head) return
      watch.observe(head)
      for (const child of head.children) watch.observe(child)
    }
    watchTitle()
    // A title whose parts come and go (a crumb, a status): what arrives is watched too, and the bar fits again.
    const parts =
      head && typeof MutationObserver !== 'undefined'
        ? new MutationObserver(() => {
            watchTitle()
            refit()
          })
        : null
    if (head) parts?.observe(head, { childList: true })
    return () => {
      cancelAnimationFrame(frame)
      watch.disconnect()
      parts?.disconnect()
    }
  }, [])

  return (
    <header ref={bar} data-fold="0" className={`@container/topbar ${topBarFrame}`}>
      <SidebarToggle where="topbar" />
      <div ref={title} className="flex min-w-28 flex-1 items-center gap-2 fold-4:min-w-16">
        {children}
      </div>
      <div ref={end} className="flex shrink-0 items-center gap-1.5 fold-3:gap-1">
        <FoldContext.Provider value={fold}>{actions}</FoldContext.Provider>
        <NotificationBell />
      </div>
    </header>
  )
}
