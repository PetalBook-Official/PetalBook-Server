import { useLayoutEffect, useRef, useSyncExternalStore } from 'react'

// The part of the page that is in view: what the on-screen keyboard has not covered. A phone's keyboard shrinks the
// visual viewport and leaves the layout viewport (`innerHeight`) as it was, so the difference is the keyboard.
//
// The viewport changes on every scroll while the keyboard is up. What only needs to know whether the keyboard is
// up (the page, to swap its toolbar for the bar) gets a yes or no and is drawn again when that changes; what is
// placed by the viewport (the bar) is moved through `useViewportFrame`, at most once a frame, without drawing.
export interface ViewportBox {
  height: number
  width: number
  // Where the visible part starts, in the layout viewport (it is not 0 when the page is scrolled under the keyboard).
  offsetTop: number
  offsetLeft: number
}

// A bar or a toolbar of the browser is far less than this; a keyboard is far more.
const KEYBOARD_MIN = 120

const viewport = () => (typeof window === 'undefined' ? null : window.visualViewport)

export function readViewport(): ViewportBox | null {
  const vv = viewport()
  if (!vv) return null
  const { height, width, offsetTop, offsetLeft } = vv
  return { height, width, offsetTop, offsetLeft }
}

function keyboardOpen(): boolean {
  const vv = viewport()
  // Zooming in with two fingers shrinks it too, and is not a keyboard.
  return !!vv && vv.scale <= 1.01 && vv.height < window.innerHeight - KEYBOARD_MIN
}

function subscribe(onChange: () => void) {
  const vv = viewport()
  vv?.addEventListener('resize', onChange)
  vv?.addEventListener('scroll', onChange)
  window.addEventListener('resize', onChange)
  return () => {
    vv?.removeEventListener('resize', onChange)
    vv?.removeEventListener('scroll', onChange)
    window.removeEventListener('resize', onChange)
  }
}

// Whether the on-screen keyboard is up. Where there is no visual viewport (a test, an old browser) there is no
// keyboard to make room for.
export function useKeyboardOpen(): boolean {
  return useSyncExternalStore(subscribe, keyboardOpen, () => false)
}

// Calls `onFrame` with the viewport: once at once, and then on the frame after it changes (several changes in one
// frame are one call). Nothing is drawn again for it: `onFrame` moves what it places itself.
export function useViewportFrame(onFrame: (box: ViewportBox) => void) {
  const latest = useRef(onFrame)
  useLayoutEffect(() => {
    latest.current = onFrame
  })
  useLayoutEffect(() => {
    const now = readViewport()
    if (now) latest.current(now)
    let frame = 0
    const unsubscribe = subscribe(() => {
      if (frame) return
      frame = requestAnimationFrame(() => {
        frame = 0
        const box = readViewport()
        if (box) latest.current(box)
      })
    })
    return () => {
      unsubscribe()
      cancelAnimationFrame(frame)
    }
  }, [])
}
