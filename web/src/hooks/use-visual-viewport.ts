import { useSyncExternalStore } from 'react'

// The part of the page that is in view: what the on-screen keyboard has not covered. A phone's keyboard shrinks the
// visual viewport and leaves the layout viewport (`innerHeight`) as it was, so the difference is the keyboard.
export interface VisualViewportState {
  height: number
  width: number
  // Where the visible part starts, in the layout viewport (it is not 0 when the page is scrolled under the keyboard).
  offsetTop: number
  offsetLeft: number
  keyboard: boolean
}

const NONE: VisualViewportState = { height: 0, width: 0, offsetTop: 0, offsetLeft: 0, keyboard: false }
// A bar or a toolbar of the browser is far less than this; a keyboard is far more.
const KEYBOARD_MIN = 120

let cached: VisualViewportState = NONE

function read(): VisualViewportState {
  const vv = typeof window === 'undefined' ? null : window.visualViewport
  if (!vv) return NONE
  // Zooming in with two fingers shrinks it too, and is not a keyboard.
  const keyboard = vv.scale <= 1.01 && vv.height < window.innerHeight - KEYBOARD_MIN
  const { height, width, offsetTop, offsetLeft } = vv
  const same =
    cached.height === height &&
    cached.width === width &&
    cached.offsetTop === offsetTop &&
    cached.offsetLeft === offsetLeft &&
    cached.keyboard === keyboard
  if (!same) cached = { height, width, offsetTop, offsetLeft, keyboard }
  return cached
}

function subscribe(onChange: () => void) {
  const vv = typeof window === 'undefined' ? null : window.visualViewport
  vv?.addEventListener('resize', onChange)
  vv?.addEventListener('scroll', onChange)
  window.addEventListener('resize', onChange)
  return () => {
    vv?.removeEventListener('resize', onChange)
    vv?.removeEventListener('scroll', onChange)
    window.removeEventListener('resize', onChange)
  }
}

// Where there is no visual viewport (a test, an old browser) there is no keyboard to make room for.
export function useVisualViewport(): VisualViewportState {
  return useSyncExternalStore(subscribe, read, () => NONE)
}
