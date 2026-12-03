import { useRef, useState } from 'react'
import type { Editor } from '@tiptap/core'
import { ImagePlus, Paperclip } from 'lucide-react'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { getUploadOriginal, setUploadOriginal } from '@/lib/uploadPrefs'
import { t } from '@/i18n'
import { uploadFiles, type UploadMode } from './pageFiles'

// The two hidden file inputs of the editor, for whatever opens them: pictures and any file. The editor keeps its
// selection while a picker is open, so the files go where the cursor was. `inputs` is to be drawn once, anywhere.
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

// Two toolbar buttons that open a file picker: pictures (with the choice of
// uploading them as they are) and any file.
export function UploadButtons({ editor }: { editor: Editor }) {
  const { pickImage, pickFile, inputs } = useFilePickers(editor)
  const [original, setOriginal] = useState(getUploadOriginal)

  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger
          render={
            <Button
              type="button"
              variant="ghost"
              size="icon-sm"
              title={t.files.imageMenu}
              aria-label={t.files.imageMenu}
              className="text-muted-foreground"
              onMouseDown={(e) => e.preventDefault()}
            />
          }
        >
          <ImagePlus />
        </DropdownMenuTrigger>
        <DropdownMenuContent align="start" className="min-w-44">
          <DropdownMenuItem onClick={() => pickImage()}>
            <ImagePlus />
            {t.files.chooseImage}
          </DropdownMenuItem>
          <DropdownMenuSeparator />
          <DropdownMenuCheckboxItem
            checked={original}
            onCheckedChange={(on) => {
              setOriginal(on)
              setUploadOriginal(on)
            }}
          >
            {t.files.keepOriginal}
          </DropdownMenuCheckboxItem>
        </DropdownMenuContent>
      </DropdownMenu>
      <Button
        type="button"
        variant="ghost"
        size="icon-sm"
        title={t.files.attach}
        aria-label={t.files.attach}
        className="text-muted-foreground"
        onMouseDown={(e) => e.preventDefault()}
        onClick={() => pickFile()}
      >
        <Paperclip />
      </Button>
      {inputs}
    </>
  )
}
