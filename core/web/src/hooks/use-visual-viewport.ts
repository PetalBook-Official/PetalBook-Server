import { useSyncExternalStore } from 'react'

// The part of the page that is in view: what the on-screen keyboard has not covered. A phone's keyboard shrinks the
// visual viewport and leaves the layout viewport (`innerHeight`) as it was, so the difference is the keyboard.
//
// The viewport changes on every scroll while the keyboard is up. What needs to know whether the keyboard is up (the
// page, to swap its toolbar for the bar) gets a yes or no and is drawn again only when that changes. Nothing is
// placed by the viewport: while the keyboard is up the page is laid out inside it (editor/keyboardShell.ts).

// A bar or a toolbar of the browser is far less than this; a keyboard is far more.
const KEYBOARD_MIN = 120

const viewport = () => (typeof window === 'undefined' ? null : window.visualViewport)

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
