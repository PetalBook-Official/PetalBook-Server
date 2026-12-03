import { useState, useSyncExternalStore } from 'react'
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
// page can be written. `bar` says the bar is up (see useKeyboardBar): the `/` menu is then drawn in its panel.
export function EditorTools({ editor, bar }: { editor: Editor; bar: boolean }) {
  const { pickImage, pickFile, inputs } = useFilePickers(editor)
  const [dock, setDock] = useState<HTMLElement | null>(null)
  return (
    <>
      {inputs}
      <SlashMenu editor={editor} env={{ pickImage, pickFile }} dock={bar ? dock : null} />
      {bar && <KeyboardBar editor={editor} onDock={setDock} />}
      <BlockHandleLayer editor={editor} bar={bar} />
      <Announcer editor={editor} />
    </>
  )
}
