// @vitest-environment jsdom
import { act } from 'react'
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { docToMarkdown, type DocJSON } from '@/markdown'
import { typeText } from '@/markdown/testTyping'
import { click, settle } from '@/testing/harness'
import { closeEditorPage, editorOf, installPageShims, openEditorPage } from './editorPageKit'
import { blockHandleOf } from './block/BlockHandle'
import { SHELL_ATTR } from './keyboardShell'
import { slashOf } from './slash/slashMenu'

// The bar above a phone's keyboard, the page's shell it is the last row of, and the list above it. jsdom has no
// keyboard, no visual viewport and no layout: the viewport is stood in for by an object the tests change, and what
// is measured is stood in for where a test needs it. Real scrolling cannot be seen here; what can is that nothing is
// placed by script on a scroll.

beforeAll(installPageShims)
let scrollY = 0
const scrollTo = vi.fn((_x: number, y: number) => void (scrollY = y))
beforeEach(() => {
  localStorage.clear()
  scrollY = 0
  scrollTo.mockClear()
  window.scrollTo = scrollTo as unknown as typeof window.scrollTo
  Object.defineProperty(window, 'scrollY', { get: () => scrollY, configurable: true })
})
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
  const listeners = { resize: new Set<() => void>(), scroll: new Set<() => void>() }
  type Kind = keyof typeof listeners
  const vv: FakeViewport & {
    addEventListener: (t: Kind, f: () => void) => void
    removeEventListener: (t: Kind, f: () => void) => void
  } = {
    height,
    width: 375,
    offsetTop: 0,
    offsetLeft: 0,
    scale: 1,
    addEventListener: (t, f) => void listeners[t].add(f),
    removeEventListener: (t, f) => void listeners[t].delete(f),
  }
  Object.defineProperty(window, 'visualViewport', { value: vv, configurable: true })
  Object.defineProperty(window, 'innerHeight', { value: 800, configurable: true })
  const fire = (kind: Kind, patch: Partial<FakeViewport>) =>
    act(async () => {
      Object.assign(vv, patch)
      listeners[kind].forEach((f) => f())
    })
  return {
    vv,
    resize: (patch: Partial<FakeViewport>) => fire('resize', patch),
    scroll: (patch: Partial<FakeViewport>) => fire('scroll', patch),
  }
}

const q = <T extends Element = HTMLElement>(sel: string) => document.querySelector<T>(sel)
const bar = () => q('[role="toolbar"][aria-label="编辑工具"]')
const topToolbar = () => q('[role="toolbar"][aria-label="格式"]')
const byLabel = (label: string) => bar()!.querySelector<HTMLButtonElement>(`[aria-label="${label}"]`)!
const labels = () => [...bar()!.querySelectorAll('button')].map((b) => b.getAttribute('aria-label'))
const shell = () => q(`[${SHELL_ATTR}]`)
const scroller = () => q('[data-keyboard-scroller]')!
const list = () => q('[data-keyboard-list]')
const listShown = () => !!list() && !list()!.classList.contains('hidden')
const turnRow = (label: string) =>
  [...list()!.querySelectorAll<HTMLButtonElement>('[aria-label="转换为"] button')].find((b) => b.textContent === label)!
const outlined = () => q('.pb-block-active')
const inBlockMode = () => listShown() && !!list()!.querySelector('[role="group"][aria-label="块的操作"]')
const sheetButton = (label: string) =>
  [...list()!.querySelectorAll<HTMLButtonElement>('button')].find(
    (b) => b.textContent === label || b.getAttribute('aria-label') === label,
  )!
const scrim = () => q('[data-keyboard-scrim]')
const markdown = () => docToMarkdown(editorOf().getJSON() as DocJSON).trim()
const focusEditor = () => act(async () => void editorOf().commands.focus('end'))
// The focus a tap gives a button: the press first, then the browser's own focus.
function tapFocus(el: HTMLElement) {
  el.dispatchEvent(new MouseEvent('pointerdown', { bubbles: true, cancelable: true }))
  el.focus()
}
const tick = () => act(() => new Promise<void>((r) => setTimeout(r, 10)))
const frame = () => act(() => new Promise<void>((r) => requestAnimationFrame(() => r())))
const root = document.documentElement

async function up(md: string) {
  const v = viewport(400)
  await openEditorPage(md)
  await focusEditor()
  await settle(() => bar() !== null, 'the bar')
  // The look for the cursor the bar takes as it comes up is over before a test stands in for what is measured.
  await frame()
  return v
}
const selectIn = (n: number, offset = 2) =>
  act(async () => {
    const doc = editorOf().state.doc
    let pos = 0
    for (let i = 0; i < n; i++) pos += doc.child(i).nodeSize
    editorOf().commands.setTextSelection(pos + offset)
  })

describe('when the bar is up', () => {
  it('is not, while the keyboard is down, or for someone who cannot write', async () => {
    viewport(800)
    await openEditorPage('正文')
    await focusEditor()
    await tick()
    expect(bar()).toBeNull()
    expect(shell()).toBeNull()
    expect(topToolbar()).not.toBeNull()
    await closeEditorPage()
    viewport(400)
    await openEditorPage('正文', 'viewer')
    await focusEditor()
    await tick()
    expect(bar()).toBeNull()
    expect(shell()).toBeNull()
  })

  it('is not when the page is zoomed in with two fingers, which also makes the visible part smaller', async () => {
    const { resize } = viewport(800)
    await openEditorPage('正文')
    await focusEditor()
    await resize({ height: 400, scale: 2 })
    await tick()
    expect(bar()).toBeNull()
    expect(shell()).toBeNull()
  })

  it('is the last row of the page shell, which is as tall as what the keyboard leaves; the page scrolls inside', async () => {
    const { resize } = viewport(400)
    await openEditorPage('正文')
    expect(bar()).toBeNull()
    await focusEditor()
    await settle(() => bar() !== null, 'the bar')
    const s = shell()!
    expect(s).not.toBeNull()
    expect(root.hasAttribute(SHELL_ATTR)).toBe(true)
    expect(root.style.getPropertyValue('--vvh')).toBe('400px')
    // The page and its top bar are in the shell, the page in the scroller, the bar after it, in the flow.
    expect(s.contains(scroller())).toBe(true)
    expect(scroller().contains(editorOf().view.dom)).toBe(true)
    expect(s.lastElementChild!.contains(bar())).toBe(true)
    expect(scroller().contains(bar())).toBe(false)
    for (const el of [bar()!, ...bar()!.querySelectorAll<HTMLElement>('*')]) {
      expect(el.style.top).toBe('')
      expect(el.style.transform).toBe('')
    }
    // The keyboard getting taller (another keyboard, the phone turned): only the height is written.
    await resize({ height: 300 })
    expect(root.style.getPropertyValue('--vvh')).toBe('300px')
    await resize({ height: 800 })
    await tick()
    expect(bar()).toBeNull()
    expect(shell()).toBeNull()
    expect(root.hasAttribute(SHELL_ATTR)).toBe(false)
    expect(root.style.getPropertyValue('--vvh')).toBe('')
  })

  it('writes nothing to the page while it scrolls, except putting back a pan of the document', async () => {
    const { scroll } = await up('甲\n\n乙\n')
    scrollTo.mockClear()
    const watched = [shell()!, root, ...shell()!.lastElementChild!.querySelectorAll<HTMLElement>('*')]
    const before = watched.map((el) => el.getAttribute('style'))
    const changes: MutationRecord[] = []
    const watch = new MutationObserver((r) => changes.push(...r))
    watch.observe(shell()!.lastElementChild!, { attributes: true, subtree: true, childList: true })
    watch.observe(root, { attributes: true })
    watch.observe(shell()!, { attributes: true })
    for (let i = 1; i <= 10; i++) await scroll({ offsetTop: 0 })
    await frame()
    expect(scrollTo).not.toHaveBeenCalled()
    // iOS panned the document to show the cursor: it is put back, and that is all.
    await scroll({ offsetTop: 120 })
    expect(scrollTo).toHaveBeenCalledTimes(1)
    expect(scrollTo).toHaveBeenLastCalledWith(0, 0)
    await frame()
    changes.push(...watch.takeRecords())
    watch.disconnect()
    expect(changes).toEqual([])
    expect(watched.map((el) => el.getAttribute('style'))).toEqual(before)
  })

  it('keeps what is on the screen where it was when the shell comes and goes', async () => {
    const v = viewport(400)
    await openEditorPage('甲\n\n乙\n')
    await tick()
    expect(shell()).toBeNull()
    // The document is scrolled 500 down; the page's scroller starts 56 under the top of the shell.
    scrollY = 500
    const el = scroller()
    let top = 0
    Object.defineProperty(el, 'scrollTop', { get: () => top, set: (n: number) => void (top = n), configurable: true })
    el.getBoundingClientRect = () =>
      (shell() ? new DOMRect(0, 56, 375, 296) : new DOMRect(0, 56 - scrollY, 375, 2000)) as DOMRect
    // The line with the cursor is in view: nothing else moves the scroller.
    editorOf().view.coordsAtPos = () => ({ left: 0, right: 0, top: 100, bottom: 120 })
    await focusEditor()
    await settle(() => bar() !== null, 'the bar')
    await frame()
    expect(scrollTo).toHaveBeenCalledWith(0, 0)
    expect(top).toBe(500)
    // Scrolled on in the shell, then the keyboard goes: the document is scrolled to the same place.
    top = 700
    await v.resize({ height: 800 })
    await tick()
    expect(shell()).toBeNull()
    expect(scrollTo).toHaveBeenLastCalledWith(0, 700)
  })

  it('is let go of when the editor loses the focus and when the page is left', async () => {
    await up('正文')
    expect(shell()).not.toBeNull()
    await act(async () => void editorOf().commands.blur())
    await settle(() => bar() === null, 'the bar gone')
    expect(shell()).toBeNull()
    expect(root.hasAttribute(SHELL_ATTR)).toBe(false)
    await focusEditor()
    await settle(() => bar() !== null, 'the bar again')
    expect(root.hasAttribute(SHELL_ATTR)).toBe(true)
    await closeEditorPage()
    expect(root.hasAttribute(SHELL_ATTR)).toBe(false)
    expect(root.style.getPropertyValue('--vvh')).toBe('')
  })

  // At any width: a tablet or a phone on its side has too little height left for two rows of tools.
  it('takes the toolbar off the top of the page while it is there, and gives it back', async () => {
    const { resize } = viewport(400)
    await openEditorPage('正文')
    const wrapper = () => topToolbar()!.closest('.sticky')!
    const hidden = () => wrapper().className.split(' ').includes('hidden')
    expect(hidden()).toBe(false)
    await focusEditor()
    await settle(() => bar() !== null, 'the bar')
    expect(hidden()).toBe(true)
    await resize({ height: 800 })
    await tick()
    expect(hidden()).toBe(false)
  })

  it('has targets of 44px, and presses on it do not take the focus from the text', async () => {
    await up('正文')
    const buttons = [...bar()!.querySelectorAll('button')]
    expect(labels()).toEqual([
      '插入',
      '粗体',
      '斜体',
      '链接',
      '上移',
      '下移',
      '撤销',
      '重做',
      '这一块的操作',
      '收起键盘',
    ])
    // More and Done are at the end, outside the part that is swiped.
    expect(byLabel('这一块的操作').parentElement).toBe(byLabel('收起键盘').parentElement)
    expect(byLabel('这一块的操作').parentElement!.contains(byLabel('插入'))).toBe(false)
    for (const b of buttons) expect(b.className, b.getAttribute('aria-label')!).toContain('size-11')
    // (One that is off, the link with nothing selected, does not take the press at all.)
    for (const b of buttons.filter((b) => !b.disabled)) {
      const down = new MouseEvent('mousedown', { bubbles: true, cancelable: true })
      b.dispatchEvent(down)
      expect(down.defaultPrevented, b.getAttribute('aria-label')!).toBe(true)
    }
  })

  it('bold, italic, undo and redo work from it, and Done puts the keyboard away', async () => {
    await up('正文')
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
})

describe("the block's actions", () => {
  it('come up as a sheet over the bar from ⋮, with the block outlined; its close button and a tap outside put it away', async () => {
    await up('甲\n\n乙\n\n丙\n')
    await selectIn(1)
    await tick()
    expect(listShown()).toBe(false)
    expect(scrim()).toBeNull()
    await click(byLabel('这一块的操作'))
    expect(inBlockMode()).toBe(true)
    expect(byLabel('这一块的操作').getAttribute('aria-expanded')).toBe('true')
    // Over the bar, from the bottom, as tall as what is in it and never all of what is in view.
    expect(list()!.nextElementSibling).toBe(bar())
    expect(list()!.className).toContain('absolute')
    expect(list()!.className).toContain('bottom-0')
    expect(list()!.className).toContain('pb-bar-sheet-up')
    expect(list()!.className).toContain('max-h-[calc(var(--vvh,100dvh)-3.5rem)]')
    expect(list()!.style.height).toBe('')
    expect(list()!.className).not.toMatch(/(^|\s)h-/)
    expect([...list()!.querySelectorAll('button')].map((b) => b.getAttribute('aria-label') ?? b.textContent)).toEqual([
      '返回编辑工具',
      '创建副本',
      '删除',
      // (Not what it already is.)
      '标题 1',
      '标题 2',
      '标题 3',
      '标题 4',
      '无序列表',
      '有序列表',
      '待办列表',
      '引用',
      '代码块',
    ])
    for (const b of list()!.querySelectorAll('button')) expect(b.className).toMatch(/min-h-(11|16)|size-11/)
    expect(sheetButton('删除').className).toContain('text-destructive')
    expect(outlined()!.textContent).toBe('乙')
    // The bar stays what it is, under the sheet.
    expect(labels()[0]).toBe('插入')
    await click(sheetButton('返回编辑工具'))
    expect(listShown()).toBe(false)
    expect(outlined()).toBeNull()
    expect(blockHandleOf(editorOf()).state.menu).toBeNull()

    // A tap on what is dimmed behind it closes it too, and the focus stays in the text.
    await click(byLabel('这一块的操作'))
    const down = new MouseEvent('mousedown', { bubbles: true, cancelable: true })
    scrim()!.dispatchEvent(down)
    expect(down.defaultPrevented).toBe(true)
    await click(scrim()!)
    expect(listShown()).toBe(false)
    expect(scrim()).toBeNull()
    expect(editorOf().view.hasFocus()).toBe(true)
  })

  it('goes down as it came up: a picture of the sheet slides away, which nothing can press, and is taken off', async () => {
    await up('甲\n\n乙\n')
    await selectIn(0)
    await tick()
    await click(byLabel('这一块的操作'))
    const ghost = () => q('[data-keyboard-ghost]')
    expect(ghost()).toBeNull()
    await click(sheetButton('返回编辑工具'))
    expect(listShown()).toBe(false)
    const g = ghost()!
    expect(g.className).toContain('pb-bar-sheet-down')
    expect(g.className).not.toContain('pb-bar-sheet-up')
    expect(g.classList.contains('hidden')).toBe(false)
    // It shows what the sheet held, and is no part of the page for a finger or a screen reader.
    expect(g.textContent).toContain('创建副本')
    expect(g.inert).toBe(true)
    expect(g.getAttribute('aria-hidden')).toBe('true')
    expect(g.querySelector('[id]')).toBeNull()
    expect(document.querySelectorAll('[data-keyboard-list]').length).toBe(1)
    await act(async () => void g.dispatchEvent(new Event('animationend')))
    expect(ghost()).toBeNull()
  })

  it('a finger dragged on the sheet or behind it does not move the page, only a list that has more than fits', async () => {
    await up('甲\n\n乙\n')
    await selectIn(0)
    await tick()
    const drag = (el: Element) => {
      const e = new Event('touchmove', { bubbles: true, cancelable: true })
      el.dispatchEvent(e)
      return e.defaultPrevented
    }
    // With no sheet, the bar is left to the browser.
    expect(drag(byLabel('粗体'))).toBe(false)
    await click(byLabel('这一块的操作'))
    expect(drag(scrim()!)).toBe(true)
    expect(scrim()!.className).toContain('touch-none')
    // What is in the sheet fits: there is nothing to scroll, and the drag must not go on to the page.
    expect(drag(sheetButton('创建副本'))).toBe(true)
    // More than fits: the list scrolls.
    const scrollerEl = list()!.querySelector<HTMLElement>('[data-sheet-scroll]')!
    Object.defineProperty(scrollerEl, 'scrollHeight', { value: 500, configurable: true })
    Object.defineProperty(scrollerEl, 'clientHeight', { value: 200, configurable: true })
    expect(drag(sheetButton('创建副本'))).toBe(false)
    // The bar is still swiped sideways.
    expect(drag(byLabel('粗体'))).toBe(false)
  })

  it('Move up and Move down are in the bar and can be pressed again and again, with the focus in the text', async () => {
    await up('甲\n\n乙乙\n\n丙\n')
    const editor = editorOf()
    await selectIn(1)
    await tick()
    for (const label of ['下移', '下移', '上移', '上移', '上移']) {
      const button = byLabel(label)
      if (button.disabled) continue
      // A tap can focus the button before its click (the browser's own focus on a tap): it gives the focus back.
      await act(async () => tapFocus(button))
      expect(document.activeElement, label).toBe(editor.view.dom)
      await click(button)
      await tick()
      expect(editor.view.hasFocus(), label).toBe(true)
      expect(editor.state.selection.$from.parent.textContent, label).toBe('乙乙')
      expect(editor.state.selection.$from.parentOffset, label).toBe(1)
      expect(listShown(), label).toBe(false)
      expect(bar(), label).not.toBeNull()
    }
    expect(markdown()).toBe('乙乙\n\n甲\n\n丙')
    // At the top: Move up is off, the rest is as it was.
    expect(byLabel('上移').disabled).toBe(true)
    expect(byLabel('下移').disabled).toBe(false)
  })

  it('a move is told to assistive technology', async () => {
    await up('甲\n\n乙\n')
    await selectIn(1)
    await tick()
    await click(byLabel('上移'))
    const status = [...document.querySelectorAll('[role="status"][aria-live="polite"]')].map((s) => s.textContent)
    expect(status.some((s) => s?.startsWith('已上移'))).toBe(true)
  })

  it('Duplicate and Delete do their work and close the sheet, with the focus in the text', async () => {
    for (const [label, want] of [
      ['创建副本', '甲\n\n甲\n\n乙'],
      ['删除', '乙'],
    ]) {
      await up('甲\n\n乙\n')
      const editor = editorOf()
      await selectIn(0)
      await tick()
      await click(byLabel('这一块的操作'))
      await act(async () => tapFocus(sheetButton(label)))
      expect(document.activeElement, label).toBe(editor.view.dom)
      await click(sheetButton(label))
      await tick()
      expect(markdown(), label).toBe(want)
      expect(editor.view.hasFocus(), label).toBe(true)
      expect(blockHandleOf(editor).state.menu, label).toBeNull()
      expect(listShown(), label).toBe(false)
      expect(outlined(), label).toBeNull()
      await closeEditorPage()
    }
  })

  it('a choice of Turn into turns the block and closes the sheet', async () => {
    await up('甲\n\n乙\n')
    await selectIn(0)
    await tick()
    await click(byLabel('这一块的操作'))
    await act(async () => tapFocus(turnRow('标题 2')))
    await click(turnRow('标题 2'))
    expect(markdown()).toBe('## 甲\n\n乙')
    expect(editorOf().view.hasFocus()).toBe(true)
    expect(listShown()).toBe(false)
  })

  it('has no Turn into for a block that cannot be turned into anything', async () => {
    await up('```\ncode\n```\n\n乙\n')
    await selectIn(0)
    await tick()
    await click(byLabel('这一块的操作'))
    expect(inBlockMode()).toBe(true)
    expect(list()!.querySelector('[aria-label="转换为"]')).toBeNull()
    expect([...list()!.querySelectorAll('button')].map((b) => b.getAttribute('aria-label') ?? b.textContent)).toEqual([
      '返回编辑工具',
      '创建副本',
      '删除',
    ])
  })

  it('ends when the cursor goes to another block, on Escape, and when the keyboard closes', async () => {
    const { resize } = await up('甲\n\n乙\n')
    const open = async () => {
      await selectIn(0)
      await tick()
      await click(byLabel('这一块的操作'))
      expect(inBlockMode()).toBe(true)
    }
    await open()
    // Typing in the block keeps it.
    await act(async () => void typeText(editorOf(), '子'))
    expect(inBlockMode()).toBe(true)
    await selectIn(1)
    await tick()
    expect(inBlockMode()).toBe(false)
    expect(outlined()).toBeNull()

    await open()
    await act(async () => {
      editorOf().view.dom.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
    })
    expect(inBlockMode()).toBe(false)

    await open()
    await resize({ height: 800 })
    await tick()
    expect(bar()).toBeNull()
    expect(blockHandleOf(editorOf()).state.menu).toBeNull()
    expect(outlined()).toBeNull()
  })

  it('ends when / is typed, which opens its list in its place', async () => {
    await up('甲\n')
    await selectIn(0)
    await click(byLabel('这一块的操作'))
    await act(async () => {
      editorOf().commands.focus('end')
      typeText(editorOf(), ' /')
    })
    await tick()
    expect(inBlockMode()).toBe(false)
    expect(q('[data-testid="slash-menu"]')).not.toBeNull()
    expect(listShown()).toBe(true)
  })

  it('has no block to act on in a footnote, and the button says so', async () => {
    await up('甲[^1]\n\n[^1]: 注\n')
    await act(async () => void editorOf().commands.setTextSelection(editorOf().state.doc.content.size - 2))
    await tick()
    expect(byLabel('这一块的操作').disabled).toBe(true)
  })
})

describe('the / list above the bar', () => {
  const typeAtEnd = (s: string) =>
    act(async () => {
      editorOf().commands.focus('end')
      typeText(editorOf(), s)
    })

  it('opens with +, as a sheet of tiles, and typing goes on filtering it', async () => {
    await up('')
    expect(listShown()).toBe(false)
    await click(byLabel('插入'))
    expect(editorOf().state.doc.textContent).toBe('/')
    expect(listShown()).toBe(true)
    // Above the bar, not floating at the cursor.
    const menu = q('[data-testid="slash-menu"]')!
    expect(list()!.contains(menu)).toBe(true)
    expect(list()!.nextElementSibling).toBe(bar())
    const rows = () => [...menu.querySelectorAll<HTMLElement>('[role="option"]')]
    expect(rows().length).toBeGreaterThan(5)
    for (const r of rows()) expect(r.className).toContain('min-h-16')
    await typeAtEnd('bt')
    expect(rows().map((r) => r.textContent)).toEqual(['标题 1', '标题 2', '标题 3', '标题 4'])
    // Few rows: nothing gives the list, or the menu in it, a height of its own.
    for (const el of [list()!, ...list()!.querySelectorAll<HTMLElement>('*')]) {
      const cls = el.getAttribute('class') ?? ''
      expect(el.style.height, cls).toBe('')
      expect(cls).not.toMatch(/(^|\s)h-(full|\d|\[)/)
    }
    // A row is chosen with a tap; the cursor is still in the text.
    await click(rows()[0])
    expect(markdown()).toBe('#')
    expect(editorOf().isActive('heading')).toBe(true)
    expect(listShown()).toBe(false)
  })
})

describe('the cursor', () => {
  it('is brought above a sheet that comes up over the line it is on', async () => {
    await up('甲\n\n乙\n')
    const el = scroller()
    let top = 100
    Object.defineProperty(el, 'scrollTop', { get: () => top, set: (n: number) => void (top = n), configurable: true })
    // The scroller ends at 350; the sheet starts at 200; the line with the cursor ends at 230.
    el.getBoundingClientRect = () => new DOMRect(0, 56, 375, 294)
    list()!.getBoundingClientRect = () => new DOMRect(0, 200, 375, 198)
    editorOf().view.coordsAtPos = () => ({ left: 0, right: 0, top: 210, bottom: 230 })
    await click(byLabel('插入'))
    await frame()
    expect(top).toBe(100 + 230 - (200 - 8))
    // A line that is in view is left alone.
    editorOf().view.coordsAtPos = () => ({ left: 0, right: 0, top: 100, bottom: 120 })
    await act(async () => slashOf(editorOf()).dismiss())
    await frame()
    expect(top).toBe(138)
  })
})
