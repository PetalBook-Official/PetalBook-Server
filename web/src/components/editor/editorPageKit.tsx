// Test helpers for the whole page editor: the page mounted as it is in the app, over the fixture server, with a page
// of the given text in a space someone else owns, in which the signed-in person has the given role.

import type { Editor } from '@tiptap/core'
import { FileOpsProvider } from '@/components/files/FileOps'
import { QuickCaptureProvider } from '@/components/layout/QuickCapture'
import { SidebarProvider } from '@/components/ui/sidebar'
import PageEditor from '@/pages/PageEditor'
import { sharedSpace } from '@/api/fixtures/data/model'
import { installDomShims, mount, settle, type FxMounted } from '@/testing/harness'

let mounted: FxMounted | undefined

// What a test file does once, before its tests: the shims the page asks for, and what jsdom lacks of layout.
export function installPageShims() {
  installDomShims()
  if (!Range.prototype.getClientRects) {
    Range.prototype.getClientRects = () => [] as unknown as DOMRectList
    Range.prototype.getBoundingClientRect = () => new DOMRect()
  }
  document.elementFromPoint ??= () => null
}

export async function openEditorPage(body: string, role: 'editor' | 'viewer' = 'editor') {
  mounted = await mount(null, {
    signIn: true,
    fixtures: { mode: 'accounts' },
    entries: (fx) => {
      const space = sharedSpace(fx.data, role).info.id
      const page = fx.on(space)('POST', '/pages', { folder: 'Notes', meta: { title: '当前页' }, body }).body as {
        id: string
      }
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

export async function closeEditorPage() {
  await mounted?.unmount()
  mounted = undefined
}

export const bodyEl = () => document.querySelector<HTMLElement>('.pb-prose')!
export const editorOf = () => (bodyEl() as unknown as { editor: Editor }).editor
