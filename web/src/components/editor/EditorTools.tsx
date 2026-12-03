import { useState, useSyncExternalStore } from 'react'
import { createPortal } from 'react-dom'
import type { Editor } from '@tiptap/core'
import { BlockHandleLayer } from './block/BlockHandleLayer'
import { KeyboardBar } from './KeyboardBar'
import { blockHandleOf } from './block/BlockHandle'
import { SlashMenu } from './slash/SlashMenu'
import { useFilePickers } from './useFilePickers'

// What a screen reader is told about what a block action did ("Moved up"), in a region that is always there.
function Announcer({ editor }: { editor: Editor }) {
  const storage = blockHandleOf(editor)
  const message = useSyncExternalStore(
    (cb) => {
      storage.listeners.add(cb)
      return () => void storage.listeners.delete(cb)
    },
    () => storage.state.message,
  )
  return (
    <div role="status" aria-live="polite" className="sr-only">
      {message}
    </div>
  )
}

// What the page editor draws over its text besides the pickers and popovers of its own: the `/` menu, the handle
// beside a block, the bar above a phone's keyboard, and the file inputs the menu opens. Mounted only where the
// page can be written. `bar` is where the bar is drawn while it is up (see useKeyboardBar; the last row of the page's
// shell, keyboardShell.ts), null while it is not: the `/` menu is then drawn in the list above it.
export function EditorTools({ editor, bar }: { editor: Editor; bar: HTMLElement | null }) {
  const { pickImage, pickFile, inputs } = useFilePickers(editor)
  const [dock, setDock] = useState<HTMLElement | null>(null)
  return (
    <>
      {inputs}
      <SlashMenu editor={editor} env={{ pickImage, pickFile }} dock={bar ? dock : null} />
      {bar && createPortal(<KeyboardBar editor={editor} onDock={setDock} />, bar)}
      <BlockHandleLayer editor={editor} bar={!!bar} />
      <Announcer editor={editor} />
    </>
  )
}
