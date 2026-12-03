import { useRef } from 'react'
import type { Editor } from '@tiptap/core'
import { setUploadOriginal } from '@/lib/uploadPrefs'
import { uploadFiles, type UploadMode } from './pageFiles'

// The two hidden file inputs of the editor, for whatever opens them: pictures and any file. The editor keeps its
// selection while a picker is open, so the files go where the cursor was. `inputs` is to be drawn once, anywhere.
//
// Pictures are picked to be compressed or as they are (`original`). The choice is remembered as the image menu of
// the toolbar remembered its tick: in the preference that the settings and an image's popover show, and that
// pasted and dropped pictures follow too.
export function useFilePickers(editor: Editor) {
  const images = useRef<HTMLInputElement>(null)
  const files = useRef<HTMLInputElement>(null)

  const chosen = (input: HTMLInputElement, mode: UploadMode) => {
    const list = Array.from(input.files ?? [])
    // The same file can be chosen again afterwards.
    input.value = ''
    if (list.length) uploadFiles(editor, list, { mode })
  }

  return {
    // Asking for the original switches the preference on; the plain item leaves it as it is set, so that it does
    // not quietly undo what someone chose in the settings.
    pickImage: (original: boolean) => {
      if (original) setUploadOriginal(true)
      images.current?.click()
    },
    pickFile: () => files.current?.click(),
    inputs: (
      <>
        <input
          ref={images}
          type="file"
          accept="image/*"
          multiple
          hidden
          tabIndex={-1}
          aria-hidden
          onChange={(e) => chosen(e.currentTarget, 'image')}
        />
        <input
          ref={files}
          type="file"
          multiple
          hidden
          tabIndex={-1}
          aria-hidden
          onChange={(e) => chosen(e.currentTarget, 'file')}
        />
      </>
    ),
  }
}
