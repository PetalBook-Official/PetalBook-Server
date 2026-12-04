// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { act } from 'react'
import { t } from '@/i18n'
import { click, settle } from '@/testing/harness'
import { closeEditorPage, editorOf, installPageShims, openEditorPage } from '../editorPageKit'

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
  installPageShims()
})
beforeEach(() => localStorage.clear())
afterEach(closeEditorPage)

const grip = () => document.querySelector<HTMLElement>('[aria-label="块菜单"]')
async function hover() {
  const editor = editorOf()
  editor.view.posAtCoords = () => ({ pos: 2, inside: -1 })
  await act(async () => void editor.view.dom.dispatchEvent(new MouseEvent('mousemove', { bubbles: true })))
  await act(() => new Promise<void>((done) => requestAnimationFrame(() => requestAnimationFrame(() => done()))))
}

describe('the block handle in the page', () => {
  it('is beside the block under the pointer for someone who can write', async () => {
    await openEditorPage('正文')
    await hover()
    expect(grip()).not.toBeNull()
    expect(grip()!.closest('[inert]')).toBeNull()
  })

  it('is not there for someone who cannot write, and neither is a menu', async () => {
    await openEditorPage('正文', 'viewer')
    await hover()
    expect(grip()).toBeNull()
    expect(document.querySelector('[aria-label="在下方添加"]')).toBeNull()
    editorOf().view.dom.dispatchEvent(new KeyboardEvent('keydown', { key: '/', ctrlKey: true, bubbles: true }))
    await act(async () => void (await Promise.resolve()))
    expect(document.querySelector('[role^="menuitem"]')).toBeNull()
  })

  it('is out of reach while the history is shown over the editor', async () => {
    await openEditorPage('正文')
    await hover()
    expect(grip()).not.toBeNull()
    await click(document.querySelector(`[aria-label="${t.history.open}"]`))
    await settle(() => document.querySelector('[inert]') !== null, 'the editor made inert')
    // Where it is drawn, it cannot be reached: inert, and not shown.
    const g = grip()
    expect(g === null || g.closest('[inert]') !== null).toBe(true)
  })
})
