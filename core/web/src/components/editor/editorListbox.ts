// The ARIA wiring of a list that opens at the cursor while the editor keeps the focus (the `[[` picker, the `/`
// menu): the editor says it controls a popup list and which row is chosen, as a combobox does. Without it a
// screen reader hears nothing of the list.

import { useEffect } from 'react'
import type { Editor } from '@tiptap/core'

export const rowId = (base: string, index: number) => `${base}-row-${index}`

const ATTRIBUTES = ['aria-expanded', 'aria-controls', 'aria-autocomplete', 'aria-haspopup', 'aria-activedescendant']

// Set while the list is open: `listId` is the id of its role="listbox", `activeId` the id of the chosen row
// (none when there is no row).
export function useEditorListbox(editor: Editor, listId: string, activeId: string | undefined) {
  useEffect(() => {
    const dom = editor.view.dom
    dom.setAttribute('aria-expanded', 'true')
    dom.setAttribute('aria-controls', listId)
    dom.setAttribute('aria-autocomplete', 'list')
    dom.setAttribute('aria-haspopup', 'listbox')
    return () => ATTRIBUTES.forEach((a) => dom.removeAttribute(a))
  }, [editor, listId])
  useEffect(() => {
    const dom = editor.view.dom
    if (activeId) dom.setAttribute('aria-activedescendant', activeId)
    else dom.removeAttribute('aria-activedescendant')
  }, [editor, activeId])
}
