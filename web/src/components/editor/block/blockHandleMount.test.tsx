// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { act } from 'react'
import type { Editor } from '@tiptap/core'
import { FileOpsProvider } from '@/components/files/FileOps'
import { QuickCaptureProvider } from '@/components/layout/QuickCapture'
import { SidebarProvider } from '@/components/ui/sidebar'
import PageEditor from '@/pages/PageEditor'
import { sharedSpace } from '@/api/fixtures/data/model'
import { t } from '@/i18n'
import { click, installDomShims, mount, settle, type FxMounted } from '@/testing/harness'

// Where the block handle must not be: for someone who cannot write, and while the history is shown over the editor.
// The whole page is mounted over the fixture server, on a pointer that hovers.

beforeAll(() => {
  // A mouse: hovering and precise.
  window.matchMedia = ((query: string) => ({
    matches: true,
    media: query,
    addEventListener() {},
    removeEventListener() {},
    addListener() {},
    removeListener() {},
    dispatchEvent: () => false,
    onchange: null,
  })) as typeof window.matchMedia
  installDomShims()
  if (!Range.prototype.getClientRects) {
    Range.prototype.getClientRects = () => [] as unknown as DOMRectList
    Range.prototype.getBoundingClientRect = () => new DOMRect()
  }
  document.elementFromPoint ??= () => null
})
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
})

async function openPage(role: 'editor' | 'viewer') {
  m = await mount(null, {
    signIn: true,
    fixtures: { mode: 'accounts' },
    entries: (fx) => {
      const space = sharedSpace(fx.data, role).info.id
      const page = fx.on(space)('POST', '/pages', { folder: 'Notes', meta: { title: '当前页' }, body: '正文' })
        .body as { id: string }
      return [`/s/${space}/p/${page.id}`]
    },
    routes: [
      {
        path: '/s/:space/p/:id',
        element: (
          <SidebarProvider>
            <QuickCaptureProvider>
              <FileOpsProvider>
                <PageEditor />
              </FileOpsProvider>
            </QuickCaptureProvider>
          </SidebarProvider>
        ),
      },
    ],
  })
  await settle(() => document.querySelector('.pb-prose') !== null, 'the editor')
}

const body = () => document.querySelector<HTMLElement>('.pb-prose')!
const editorOf = () => (body() as unknown as { editor: Editor }).editor
const grip = () => document.querySelector<HTMLElement>('[aria-label="块菜单"]')
async function hover() {
  const editor = editorOf()
  editor.view.posAtCoords = () => ({ pos: 2, inside: -1 })
  await act(async () => void editor.view.dom.dispatchEvent(new MouseEvent('mousemove', { bubbles: true })))
  await act(() => new Promise<void>((done) => requestAnimationFrame(() => requestAnimationFrame(() => done()))))
}

describe('the block handle in the page', () => {
  it('is beside the block under the pointer for someone who can write', async () => {
    await openPage('editor')
    await hover()
    expect(grip()).not.toBeNull()
    expect(grip()!.closest('[inert]')).toBeNull()
  })

  it('is not there for someone who cannot write, and neither is a menu', async () => {
    await openPage('viewer')
    await hover()
    expect(grip()).toBeNull()
    expect(document.querySelector('[aria-label="在下方添加"]')).toBeNull()
    editorOf().view.dom.dispatchEvent(new KeyboardEvent('keydown', { key: '/', ctrlKey: true, bubbles: true }))
    await act(async () => void (await Promise.resolve()))
    expect(document.querySelector('[role^="menuitem"]')).toBeNull()
  })

  it('is out of reach while the history is shown over the editor', async () => {
    await openPage('editor')
    await hover()
    expect(grip()).not.toBeNull()
    await click(document.querySelector(`[aria-label="${t.history.open}"]`))
    await settle(() => document.querySelector('[inert]') !== null, 'the editor made inert')
    // Where it is drawn, it cannot be reached: inert, and not shown.
    const g = grip()
    expect(g === null || g.closest('[inert]') !== null).toBe(true)
  })
})
