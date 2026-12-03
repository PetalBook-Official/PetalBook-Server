import type { Editor } from '@tiptap/core'
import { SlashMenu } from './slash/SlashMenu'
import { useFilePickers } from './UploadButtons'

// What the page editor draws over its text besides the pickers and popovers of its own: the `/` menu, and the
// file inputs it opens. Mounted only where the page can be written.
export function EditorTools({ editor }: { editor: Editor }) {
  const { pickImage, pickFile, inputs } = useFilePickers(editor)
  return (
    <>
      {inputs}
      <SlashMenu editor={editor} env={{ pickImage, pickFile }} />
    </>
  )
}
