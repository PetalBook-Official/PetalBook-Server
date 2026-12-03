import type { MouseEvent, PointerEvent } from 'react'
import type { Editor } from '@tiptap/core'

// What a button of the bar above a phone's keyboard, or of the panel over it, needs so that pressing it leaves the
// focus in the text: the keyboard stays up, and the bar and the panel with it. The press does not take the focus
// (pointer and mouse), and where the browser focuses the button all the same (the focus a tap gives on its click),
// the focus goes straight back to the text.
//
// Only a press sends the focus back. Focus that comes by the keyboard or from assistive technology stays on the
// button, or these could never be reached by them.
let pressedAt = 0
const PRESS_MS = 700

export function keepFocus(editor: Editor) {
  return {
    onPointerDown: (e: PointerEvent) => {
      pressedAt = Date.now()
      e.preventDefault()
    },
    onMouseDown: (e: MouseEvent) => {
      pressedAt = Date.now()
      e.preventDefault()
    },
    onFocus: () => {
      if (Date.now() - pressedAt < PRESS_MS && !editor.isDestroyed) editor.view.focus()
    },
  }
}
