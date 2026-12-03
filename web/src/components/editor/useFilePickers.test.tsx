// @vitest-environment jsdom
import { act, useEffect } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { getUploadOriginal, UPLOAD_ORIGINAL_KEY } from '@/lib/uploadPrefs'
import { cleanup, mount, pageEditor } from './pageTestKit'
import { useFilePickers } from './useFilePickers'

// The picker for pictures is opened compressed or as they are, and the choice is remembered where the image menu
// of the toolbar remembered it (the same preference the settings and the image's popover show).

beforeEach(() => localStorage.clear())
afterEach(cleanup)

type Pickers = ReturnType<typeof useFilePickers>
let pickers: Pickers | null = null
function Probe({ editor, expose }: { editor: ReturnType<typeof pageEditor>; expose: (p: Pickers) => void }) {
  const p = useFilePickers(editor)
  useEffect(() => {
    expose(p)
  })
  return p.inputs
}

describe('picking images', () => {
  it('asking for the originals is remembered, the plain item leaves the choice alone, and both open the picker', async () => {
    const editor = pageEditor('甲\n')
    const { host } = await mount(editor, <Probe editor={editor} expose={(p) => (pickers = p)} />)
    const input = host.querySelector<HTMLInputElement>('input[accept="image/*"]')!
    const opened = vi.spyOn(input, 'click').mockImplementation(() => {})
    await act(async () => pickers!.pickImage(true))
    expect(localStorage.getItem(UPLOAD_ORIGINAL_KEY)).toBe('1')
    expect(getUploadOriginal()).toBe(true)
    // Not switched off behind the back of whoever set it (in the settings too).
    await act(async () => pickers!.pickImage(false))
    expect(getUploadOriginal()).toBe(true)
    expect(opened).toHaveBeenCalledTimes(2)
  })
})
