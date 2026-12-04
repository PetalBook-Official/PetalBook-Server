// @vitest-environment jsdom
import { act, useEffect } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { getUploadOriginal, setUploadOriginal } from '@/lib/uploadPrefs'
import { cleanup, mount, pageEditor } from './pageTestKit'
import { useFilePickers } from './useFilePickers'

// Opening the picker for pictures asks nothing about compressing them and leaves the person's preference (the
// one the settings and an image's own box show) as it is.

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
  it('opens the picker and leaves the preference for originals as it is set, on or off', async () => {
    const editor = pageEditor('甲\n')
    const { host } = await mount(editor, <Probe editor={editor} expose={(p) => (pickers = p)} />)
    const input = host.querySelector<HTMLInputElement>('input[accept="image/*"]')!
    const opened = vi.spyOn(input, 'click').mockImplementation(() => {})
    await act(async () => pickers!.pickImage())
    expect(getUploadOriginal()).toBe(false)
    setUploadOriginal(true)
    await act(async () => pickers!.pickImage())
    expect(getUploadOriginal()).toBe(true)
    expect(opened).toHaveBeenCalledTimes(2)
  })
})
