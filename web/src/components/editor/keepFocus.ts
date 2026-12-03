import type { MouseEvent, PointerEvent } from 'react'
import type { Editor } from '@tiptap/core'

// What a button of the bar above a phone's keyboard, or of the panel over it, needs so that pressing it leaves the
// focus in the text: the keyboard stays up, and the bar and the panel with it. The press does not take the focus
// (pointer and mouse), and where the browser focuses the button all the same (the focus a tap gives on its click),
// the focus goes straight back to the text.
export function keepFocus(editor: Editor) {
  return {
    onPointerDown: (e: PointerEvent) => e.preventDefault(),
    onMouseDown: (e: MouseEvent) => e.preventDefault(),
    onFocus: () => {
      if (!editor.isDestroyed) editor.view.focus()
    },
  }
}
