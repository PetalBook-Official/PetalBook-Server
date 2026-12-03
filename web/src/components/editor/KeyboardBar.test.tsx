// @vitest-environment jsdom
import { act } from 'react'
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { docToMarkdown, type DocJSON } from '@/markdown'
import { typeText } from '@/markdown/testTyping'
import { click, settle } from '@/testing/harness'
import { closeEditorPage, editorOf, installPageShims, openEditorPage } from './editorPageKit'
import { blockHandleOf } from './block/BlockHandle'

// The bar above a phone's keyboard and the panel over it. jsdom has no keyboard and no visual viewport: the
// viewport is stood in for by an object the tests change.

beforeAll(installPageShims)
beforeEach(() => localStorage.clear())
afterEach(async () => {
  await closeEditorPage()
  Reflect.deleteProperty(window, 'visualViewport')
})

interface FakeViewport {
  height: number
  width: number
  offsetTop: number
  offsetLeft: number
  scale: number
}
// A phone 800 tall, 375 wide: the keyboard leaves `height` of it.
function viewport(height: number) {
  const listeners = new Set<() => void>()
  const vv: FakeViewport & {
    addEventListener: (t: string, f: () => void) => void
    removeEventListener: (t: string, f: () => void) => void
  } = {
    height,
    width: 375,
    offsetTop: 0,
    offsetLeft: 0,
    scale: 1,
    addEventListener: (_t, f) => void listeners.add(f),
    removeEventListener: (_t, f) => void listeners.delete(f),
  }
  Object.defineProperty(window, 'visualViewport', { value: vv, configurable: true })
  Object.defineProperty(window, 'innerHeight', { value: 800, configurable: true })
  return {
    vv,
    change: (patch: Partial<FakeViewport>) =>
      act(async () => {
        Object.assign(vv, patch)
        listeners.forEach((f) => f())
      }),
  }
}

const q = <T extends Element = HTMLElement>(sel: string) => document.querySelector<T>(sel)
const bar = () => q('[role="toolbar"][aria-label="编辑工具"]')
const topToolbar = () => q('[role="toolbar"][aria-label="格式"]')
const byLabel = (label: string) => bar()!.querySelector<HTMLElement>(`[aria-label="${label}"]`)!
const panel = () => q('[data-editor-bar]:not([role="toolbar"])')
const panelButton = (label: string) =>
  [...panel()!.querySelectorAll<HTMLButtonElement>('button')].find((b) => b.textContent === label)!
const markdown = () => docToMarkdown(editorOf().getJSON() as DocJSON).trim()
const focusEditor = () => act(async () => void editorOf().commands.focus('end'))
// The focus a tap gives a button: the press first, then the browser's own focus.
function tapFocus(el: HTMLElement) {
  el.dispatchEvent(new MouseEvent('pointerdown', { bubbles: true, cancelable: true }))
  el.focus()
}
const tick = () => act(() => new Promise<void>((r) => setTimeout(r, 10)))
// The bar and the panel follow the viewport on the next frame.
const frame = () => act(() => new Promise<void>((r) => requestAnimationFrame(() => r())))

describe('when the bar is up', () => {
  it('is not, while the keyboard is down, or for someone who cannot write', async () => {
    viewport(800)
    await openEditorPage('正文')
    await focusEditor()
    await tick()
    expect(bar()).toBeNull()
    expect(topToolbar()).not.toBeNull()
    await closeEditorPage()
    viewport(400)
    await openEditorPage('正文', 'viewer')
    await focusEditor()
    await tick()
    expect(bar()).toBeNull()
  })

  it('is not when the page is zoomed in with two fingers, which also makes the visible part smaller', async () => {
    const { change } = viewport(800)
    await openEditorPage('正文')
    await focusEditor()
    await change({ height: 400, scale: 2 })
    await tick()
    expect(bar()).toBeNull()
  })

  it('is pinned to the bottom of what the keyboard leaves, and follows it', async () => {
    const { change } = viewport(400)
    await openEditorPage('正文')
    expect(bar()).toBeNull()
    await focusEditor()
    await settle(() => bar() !== null, 'the bar')
    expect(bar()!.style.top).toBe('352px')
    expect(bar()!.style.width).toBe('375px')
    await change({ height: 300, offsetTop: 40 })
    await frame()
    expect(bar()!.style.top).toBe('292px')
    await change({ height: 800, offsetTop: 0 })
    await tick()
    expect(bar()).toBeNull()
  })

  it('takes the toolbar off the top of the page under 768px while it is there, and gives it back', async () => {
    const { change } = viewport(400)
    await openEditorPage('正文')
    const wrapper = () => topToolbar()!.closest('.sticky')!
    expect(wrapper().className).not.toContain('max-md:hidden')
    await focusEditor()
    await settle(() => bar() !== null, 'the bar')
    expect(wrapper().className).toContain('max-md:hidden')
    await change({ height: 800 })
    await tick()
    expect(wrapper().className).not.toContain('max-md:hidden')
  })

  it('has targets of 44px, and presses on it do not take the focus from the text', async () => {
    viewport(400)
    await openEditorPage('正文')
    await focusEditor()
    await settle(() => bar() !== null, 'the bar')
    const buttons = [...bar()!.querySelectorAll('button')]
    expect(buttons.map((b) => b.getAttribute('aria-label'))).toEqual([
      '插入',
      '这一块的操作',
      '粗体',
      '斜体',
      '链接',
      '撤销',
      '重做',
      '收起键盘',
    ])
    for (const b of buttons) expect(b.className, b.getAttribute('aria-label')!).toContain('size-11')
    // (One that is off, the link with nothing selected, does not take the press at all.)
    for (const b of buttons.filter((b) => !b.disabled)) {
      const down = new MouseEvent('mousedown', { bubbles: true, cancelable: true })
      b.dispatchEvent(down)
      expect(down.defaultPrevented, b.getAttribute('aria-label')!).toBe(true)
    }
  })

  it('bold, italic, undo and redo work from it, and Done puts the keyboard away', async () => {
    viewport(400)
    await openEditorPage('正文')
    await focusEditor()
    await settle(() => bar() !== null, 'the bar')
    await act(async () => void editorOf().commands.selectAll())
    await tick()
    await click(byLabel('粗体'))
    expect(markdown()).toBe('**正文**')
    await click(byLabel('撤销'))
    expect(markdown()).toBe('正文')
    await click(byLabel('重做'))
    expect(markdown()).toBe('**正文**')
    await click(byLabel('收起键盘'))
    await settle(() => !editorOf().isFocused, 'the keyboard put away')
    await tick()
    await settle(() => bar() === null, 'the bar gone')
  })
})

describe('the panel', () => {
  async function up(markdown: string) {
    viewport(400)
    await openEditorPage(markdown)
    await focusEditor()
    await settle(() => bar() !== null, 'the bar')
  }
  const typeAtEnd = (s: string) =>
    act(async () => {
      editorOf().commands.focus('end')
      typeText(editorOf(), s)
    })

  it('shows the / menu over the bar when + is pressed, with rows of 44px, and the text keeps the focus', async () => {
    await up('')
    expect(panel()!.classList.contains('hidden')).toBe(true)
    await click(byLabel('插入'))
    expect(editorOf().state.doc.textContent).toBe('/')
    expect(panel()!.classList.contains('hidden')).toBe(false)
    // Over the bar, not floating at the cursor.
    const menu = q('[data-testid="slash-menu"]')!
    expect(menu.closest('[data-editor-bar]')).toBe(panel())
    expect(panel()!.style.top).toBe(`${352 - 180}px`)
    expect(panel()!.style.height).toBe('180px')
    const rows = [...menu.querySelectorAll<HTMLElement>('[role="option"]')]
    expect(rows.length).toBeGreaterThan(5)
    for (const r of rows) expect(r.className).toContain('min-h-11')
    // Typing goes on filtering.
    await typeAtEnd('bt')
    expect([...menu.querySelectorAll('[role="option"]')].map((r) => r.textContent)).toEqual([
      '标题 1',
      '标题 2',
      '标题 3',
      '标题 4',
    ])
    // A row is chosen with a tap; the cursor is still in the text.
    await click(menu.querySelector('[role="option"]')!)
    expect(markdown()).toBe('#')
    expect(editorOf().isActive('heading')).toBe(true)
    expect(panel()!.classList.contains('hidden')).toBe(true)
  })

  it('is 45% of what is in view, at most 18rem', async () => {
    const { change } = viewport(400)
    await openEditorPage('')
    await focusEditor()
    await settle(() => bar() !== null, 'the bar')
    await click(byLabel('插入'))
    expect(panel()!.style.height).toBe('180px')
    await change({ height: 660 })
    await frame()
    expect(panel()!.style.height).toBe('288px')
  })

  it('opens the block menu for the block with the cursor, outlined, and the moves can be pressed again and again', async () => {
    await up('甲\n\n乙\n\n丙\n')
    await act(async () => void editorOf().commands.setTextSelection(editorOf().state.doc.child(0).nodeSize + 2))
    await tick()
    await click(byLabel('这一块的操作'))
    expect(byLabel('这一块的操作').getAttribute('aria-expanded')).toBe('true')
    expect(panel()!.textContent).toContain('转换为')
    expect(q('.pb-block-active')!.textContent).toBe('乙')
    await click(panelButton('上移'))
    expect(markdown()).toBe('乙\n\n甲\n\n丙')
    // It is at the top now; the outline went with it.
    expect(panelButton('上移').disabled).toBe(true)
    expect(q('.pb-block-active')!.textContent).toBe('乙')
    await click(panelButton('下移'))
    await click(panelButton('下移'))
    expect(markdown()).toBe('甲\n\n丙\n\n乙')
    expect(panelButton('下移').disabled).toBe(true)
    expect(panel()!.classList.contains('hidden')).toBe(false)
    // One press toggles it away, and the outline with it.
    await click(byLabel('这一块的操作'))
    expect(panel()!.classList.contains('hidden')).toBe(true)
    expect(q('.pb-block-active')).toBeNull()
  })

  it('after a move the text keeps the focus, the block the cursor and its outline, and the panel stays open', async () => {
    await up('甲\n\n乙乙\n\n丙\n')
    const editor = editorOf()
    await act(async () => void editor.commands.setTextSelection(editor.state.doc.child(0).nodeSize + 2))
    await tick()
    await click(byLabel('这一块的操作'))
    for (const label of ['下移', '下移', '上移']) {
      const button = panelButton(label)
      // A tap can focus the button before its click (the browser's own focus on a tap): it gives the focus back.
      await act(async () => tapFocus(button))
      expect(document.activeElement, label).toBe(editor.view.dom)
      await click(button)
      await tick()
      expect(editor.view.hasFocus(), label).toBe(true)
      expect(editor.state.selection.$from.parent.textContent, label).toBe('乙乙')
      expect(editor.state.selection.$from.parentOffset, label).toBe(1)
      expect(blockHandleOf(editor).state.menu, label).toBe('bar')
      expect(panel()!.classList.contains('hidden'), label).toBe(false)
      expect(q('.pb-block-active')!.textContent, label).toBe('乙乙')
      expect(bar(), label).not.toBeNull()
    }
    expect(markdown()).toBe('甲\n\n乙乙\n\n丙')
    // The buttons of the bar give the focus back too.
    await act(async () => tapFocus(byLabel('撤销')))
    expect(document.activeElement).toBe(editor.view.dom)
  })

  it('focus that comes by the keyboard stays on a button of the bar, which can be reached that way', async () => {
    await up('甲\n')
    // Long after any press. (The clock only: faked timers would hold up the editor's own focus, which waits a frame.)
    const later = Date.now() + 60_000
    const now = vi.spyOn(Date, 'now').mockReturnValue(later)
    try {
      const button = byLabel('这一块的操作')
      await act(async () => button.focus())
      expect(document.activeElement).toBe(button)
    } finally {
      now.mockRestore()
    }
  })

  it('duplicate, delete and turn-into close the panel and leave the focus in the text', async () => {
    for (const label of ['创建副本', '删除', '标题 1']) {
      await up('甲\n\n乙\n')
      const editor = editorOf()
      await act(async () => void editor.commands.setTextSelection(2))
      await tick()
      await click(byLabel('这一块的操作'))
      await act(async () => tapFocus(panelButton(label)))
      await click(panelButton(label))
      await tick()
      expect(editor.view.hasFocus(), label).toBe(true)
      expect(blockHandleOf(editor).state.menu, label).toBeNull()
      expect(panel()!.classList.contains('hidden'), label).toBe(true)
      await closeEditorPage()
    }
  })

  it('turns the block into something else, copies it and deletes it, and then closes', async () => {
    await up('甲\n\n乙\n')
    await act(async () => void editorOf().commands.setTextSelection(2))
    await tick()
    await click(byLabel('这一块的操作'))
    await click(panelButton('标题 2'))
    expect(markdown()).toBe('## 甲\n\n乙')
    expect(panel()!.classList.contains('hidden')).toBe(true)
    await click(byLabel('这一块的操作'))
    await click(panelButton('创建副本'))
    expect(markdown()).toBe('## 甲\n\n## 甲\n\n乙')
    expect(panel()!.classList.contains('hidden')).toBe(true)
    await click(byLabel('这一块的操作'))
    await click(panelButton('删除'))
    expect(markdown()).toBe('## 甲\n\n乙')
  })

  it('has no block to act on in a footnote, and the button says so', async () => {
    await up('甲[^1]\n\n[^1]: 注\n')
    await act(async () => void editorOf().commands.setTextSelection(editorOf().state.doc.content.size - 2))
    await tick()
    expect((byLabel('这一块的操作') as HTMLButtonElement).disabled).toBe(true)
  })

  it('swaps between the two: the block menu closes the / menu and + closes the block menu', async () => {
    await up('甲\n')
    await typeAtEnd(' /')
    expect(q('[data-testid="slash-menu"]')).not.toBeNull()
    await act(async () => void editorOf().commands.setTextSelection(2))
    await click(byLabel('这一块的操作'))
    expect(panel()!.querySelector('[aria-label="块的操作"]')).not.toBeNull()
    expect(q('[data-testid="slash-menu"]')).toBeNull()
    await click(byLabel('插入'))
    expect(panel()!.querySelector('[aria-label="块的操作"]')).toBeNull()
    expect(q('[data-testid="slash-menu"]')).not.toBeNull()
  })
})

describe('the cursor', () => {
  it('is kept above the bar, and above the panel when it is up', async () => {
    const scrollBy = vi.fn()
    window.scrollBy = scrollBy as unknown as typeof window.scrollBy
    viewport(400)
    await openEditorPage('甲\n\n乙\n')
    await focusEditor()
    await settle(() => bar() !== null, 'the bar')
    // The line with the cursor ends at 390; what is in view ends at 400 - 48 - 8 = 344.
    editorOf().view.coordsAtPos = () => ({ left: 0, right: 0, top: 370, bottom: 390 })
    scrollBy.mockClear()
    await act(async () => {
      await act(async () => void editorOf().commands.setTextSelection(2))
      await new Promise((r) => requestAnimationFrame(() => r(null)))
    })
    expect(scrollBy).toHaveBeenLastCalledWith({ top: 46 })
    // With the panel up it ends 180 higher.
    scrollBy.mockClear()
    await click(byLabel('插入'))
    await act(async () => void (await new Promise((r) => requestAnimationFrame(() => r(null)))))
    expect(scrollBy).toHaveBeenLastCalledWith({ top: 46 + 180 })
    // A line that is in view is left alone.
    editorOf().view.coordsAtPos = () => ({ left: 0, right: 0, top: 100, bottom: 120 })
    scrollBy.mockClear()
    await act(async () => {
      await act(async () => void editorOf().commands.setTextSelection(3))
      await new Promise((r) => requestAnimationFrame(() => r(null)))
    })
    expect(scrollBy).not.toHaveBeenCalled()
  })
})
