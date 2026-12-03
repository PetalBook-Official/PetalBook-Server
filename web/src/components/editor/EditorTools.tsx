import { useSyncExternalStore } from 'react'
import type { Editor } from '@tiptap/core'
import { BlockHandleLayer } from './block/BlockHandleLayer'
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
// beside a block, and the file inputs the menu opens. Mounted only where the page can be written.
export function EditorTools({ editor }: { editor: Editor }) {
  const { pickImage, pickFile, inputs } = useFilePickers(editor)
  return (
    <>
      {inputs}
      <SlashMenu editor={editor} env={{ pickImage, pickFile }} />
      <BlockHandleLayer editor={editor} />
      <Announcer editor={editor} />
    </>
  )
}
