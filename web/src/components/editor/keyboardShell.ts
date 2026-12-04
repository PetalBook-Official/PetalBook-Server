import { useLayoutEffect, type RefObject } from 'react'

// While the bar above a phone's keyboard is up, the editor's page is laid out inside what the keyboard leaves in
// view, and nothing of it is placed by script while the page scrolls.
//
// The page's shell (the top bar, the page, and the row for the bar at its end) is fixed to the top of the layout
// viewport and is exactly as tall as the visual viewport (`--vvh`, written only when that height changes: the
// keyboard opening or closing, the phone turning). The page scrolls inside it, in its own scroller, and the bar is
// the shell's last row, in the normal flow: the browser's own scrolling moves nothing of it. The document cannot
// scroll then (`html[data-keyboard-shell]` hides its overflow, and the shell is out of the flow); iOS still pans
// the visual viewport to show the cursor when the keyboard opens, so a pan is put back at once (rare and cheap once
// the document cannot scroll).
//
// Off again the moment the bar goes (the keyboard closes, the editor loses the focus, the page can no longer be
// written, the page is left): the attributes go, and the document is scrolled to show what the scroller showed.
// Where there is no visual viewport there is no keyboard, and nothing is done.

export const SHELL_ATTR = 'data-keyboard-shell'

export function useKeyboardShell(
  shellRef: RefObject<HTMLElement | null>,
  scrollerRef: RefObject<HTMLElement | null>,
  on: boolean,
) {
  useLayoutEffect(() => {
    const shell = shellRef.current
    const scroller = scrollerRef.current
    const vv = typeof window === 'undefined' ? null : window.visualViewport
    if (!on || !shell || !scroller || !vv) return
    const root = document.documentElement

    // Across the page's width beside a sidebar (on a tablet): the place it has in the flow.
    const host = shell.parentElement ?? shell
    let left = NaN
    let width = NaN
    const place = () => {
      const r = host.getBoundingClientRect()
      if (r.left !== left) shell.style.setProperty('--kb-left', `${(left = r.left)}px`)
      if (r.width !== width) shell.style.setProperty('--kb-width', `${(width = r.width)}px`)
    }
    let height = vv.height
    const writeHeight = () => root.style.setProperty('--vvh', `${height}px`)

    // What is on the screen stays where it is: the top of the page, seen at `seen` (where the scroller's content
    // starts, less the pan of the visual viewport), is put at the same place in the scroller.
    const seen = scroller.getBoundingClientRect().top - vv.offsetTop
    place()
    writeHeight()
    shell.setAttribute(SHELL_ATTR, '')
    root.setAttribute(SHELL_ATTR, '')
    window.scrollTo(0, 0)
    scroller.scrollTop = Math.max(0, scroller.getBoundingClientRect().top - seen)

    const onResize = () => {
      if (vv.height !== height) {
        height = vv.height
        writeHeight()
      }
      place()
    }
    // The only thing done while scrolling, and only when the document was moved after all.
    const onScroll = () => {
      if (vv.offsetTop !== 0 || window.scrollY !== 0) window.scrollTo(0, 0)
    }
    // The page's place can change with no resize of the window (a sidebar opening beside it).
    const sized = typeof ResizeObserver === 'undefined' ? null : new ResizeObserver(place)
    sized?.observe(host)
    // What is placed against the text by others (the bubble over a selection, a link's and an image's popover) looks
    // again when the window scrolls, and the window no longer does: they are told when the page scrolls instead, once
    // a frame. Nothing of the shell or the bar is moved by this.
    let told = 0
    const onPageScroll = () => {
      if (told) return
      told = requestAnimationFrame(() => {
        told = 0
        window.dispatchEvent(new Event('scroll'))
      })
    }
    scroller.addEventListener('scroll', onPageScroll, { passive: true })
    vv.addEventListener('resize', onResize)
    vv.addEventListener('scroll', onScroll)
    window.addEventListener('resize', onResize)
    return () => {
      sized?.disconnect()
      scroller.removeEventListener('scroll', onPageScroll)
      cancelAnimationFrame(told)
      vv.removeEventListener('resize', onResize)
      vv.removeEventListener('scroll', onScroll)
      window.removeEventListener('resize', onResize)
      const shown = scroller.getBoundingClientRect().top - scroller.scrollTop
      shell.removeAttribute(SHELL_ATTR)
      root.removeAttribute(SHELL_ATTR)
      root.style.removeProperty('--vvh')
      shell.style.removeProperty('--kb-left')
      shell.style.removeProperty('--kb-width')
      // (A page that is being left has nothing to show.)
      if (scroller.isConnected) {
        const top = scroller.getBoundingClientRect().top + window.scrollY
        window.scrollTo(0, Math.max(0, top - shown))
      }
    }
  }, [shellRef, scrollerRef, on])
}
