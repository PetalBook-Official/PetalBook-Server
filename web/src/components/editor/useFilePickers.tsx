import { useRef } from 'react'
import type { Editor } from '@tiptap/core'
import { uploadFiles, type UploadMode } from './pageFiles'

// The two hidden file inputs of the editor, for whatever opens them: pictures and any file. The editor keeps its
// selection while a picker is open, so the files go where the cursor was. `inputs` is to be drawn once, anywhere.
//
// Whether pictures are compressed or uploaded as they are is the person's preference, which the settings and an
// image's own box show, and which pasted and dropped pictures follow too: picking one asks nothing about it.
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
    pickImage: () => images.current?.click(),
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
