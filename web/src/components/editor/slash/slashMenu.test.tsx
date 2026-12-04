// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { act } from 'react'
import { docToMarkdown, type DocJSON } from '@/markdown'
import { typeText } from '@/markdown/testTyping'
import { t } from '@/i18n'
import { getUploadOriginal, setUploadOriginal } from '@/lib/uploadPrefs'
import { click, settle } from '@/testing/harness'
import { bodyEl, closeEditorPage, editorOf, installPageShims, openEditorPage } from '../editorPageKit'
import { openSlashMenu, slashOf } from './slashMenu'

// The `/` menu in the page editor, mounted as the page is, over the fixture server.

beforeAll(installPageShims)
beforeEach(() => localStorage.clear())
afterEach(closeEditorPage)

const openPage = openEditorPage

const markdown = () => docToMarkdown(editorOf().getJSON() as DocJSON).trim()
const text = () => editorOf().state.doc.textContent
const menu = () => document.querySelector<HTMLElement>('[data-testid="slash-menu"]')
const options = () => [...document.querySelectorAll<HTMLElement>('[data-testid="slash-menu"] [role="option"]')]
const labels = () => options().map((o) => o.textContent)
const selected = () => options().findIndex((o) => o.getAttribute('aria-selected') === 'true')

// Types at the end of the text, as the keyboard does.
async function typeAtEnd(s: string) {
  const editor = editorOf()
  await act(async () => {
    editor.commands.focus('end')
    typeText(editor, s)
  })
}
async function key(k: string, init: KeyboardEventInit = {}) {
  const event = new KeyboardEvent('keydown', { key: k, bubbles: true, cancelable: true, ...init })
  await act(async () => {
    editorOf().view.dom.dispatchEvent(event)
  })
  return event
}
const composition = (type: 'compositionstart' | 'compositionend') =>
  act(async () => {
    editorOf().view.dom.dispatchEvent(new CompositionEvent(type, { bubbles: true }))
    if (type === 'compositionend') await new Promise((r) => setTimeout(r, 30))
  })

describe('opening', () => {
  it('opens on a slash at the start of a block, with the two groups', async () => {
    await openPage('')
    expect(menu()).toBeNull()
    await typeAtEnd('/')
    expect(menu()).not.toBeNull()
    expect(labels()).toContain('标题 1')
    expect(labels()).toContain('今天的日期')
    expect(labels()).not.toContain('正文')
    const groups = [...menu()!.querySelectorAll('[role="group"]')].map((g) => g.getAttribute('aria-label'))
    expect(groups).toEqual([t.slash.groupTurn, t.slash.groupInsert])
  })

  it('opens after a space, not after a letter', async () => {
    await openPage('正文')
    await typeAtEnd('/')
    expect(menu()).toBeNull()
    await typeAtEnd(' /')
    expect(menu()).not.toBeNull()
  })

  it('opens on 、 at the start of a block (the slash of a Chinese input method) and on the wide slash', async () => {
    await openPage('')
    await typeAtEnd('、')
    expect(menu()).not.toBeNull()
    await typeAtEnd('、')
    // What follows a 、 is letters and digits only: a second 、 is punctuation, and the menu goes.
    expect(menu()).toBeNull()
    await act(async () => void editorOf().commands.clearContent())
    await typeAtEnd('正文 、')
    expect(menu()).toBeNull()
    await act(async () => void editorOf().commands.clearContent())
    await typeAtEnd('／')
    expect(menu()).not.toBeNull()
  })

  it('after 、 filters by letters only: 、 and a Chinese word is text, and Enter is a new line', async () => {
    await openPage('')
    await typeAtEnd('、bt')
    expect(labels()).toEqual(['标题 1', '标题 2', '标题 3', '标题 4'])
    await act(async () => void editorOf().commands.clearContent())
    await typeAtEnd('、表')
    expect(menu()).toBeNull()
    await key('Enter')
    expect(editorOf().state.doc.childCount).toBe(2)
    expect(editorOf().state.doc.child(0).textContent).toBe('、表')
    // A slash, narrow or wide, still filters by a Chinese word.
    await act(async () => void editorOf().commands.clearContent())
    await typeAtEnd('/表')
    expect(labels()[0]).toBe('表格')
    await act(async () => void editorOf().commands.clearContent())
    await typeAtEnd('／表')
    expect(labels()[0]).toBe('表格')
  })

  it('does not open in code, and a slash there is a slash', async () => {
    await openPage('')
    await act(async () => {
      editorOf().commands.focus('end')
      editorOf().chain().toggleCode().run()
    })
    await typeAtEnd('/')
    expect(menu()).toBeNull()
    await act(async () => void editorOf().commands.clearContent())
    await act(async () => void editorOf().chain().toggleCodeBlock().run())
    await typeAtEnd('/')
    expect(menu()).toBeNull()
    expect(text()).toBe('/')
  })

  it('does not open for someone who cannot write', async () => {
    await openPage('正文', 'viewer')
    await act(async () => {
      editorOf().commands.focus('end')
      typeText(editorOf(), ' /')
    })
    expect(menu()).toBeNull()
  })

  it('does not open while the page picker has the brackets', async () => {
    await openPage('')
    await typeAtEnd('[[ /')
    expect(menu()).toBeNull()
  })
})

describe('filtering and choosing', () => {
  it('narrows as more is typed, by pinyin, English or the Markdown token', async () => {
    await openPage('')
    await typeAtEnd('/bt')
    expect(labels()).toEqual(['标题 1', '标题 2', '标题 3', '标题 4'])
    await act(async () => void editorOf().commands.clearContent())
    await typeAtEnd('/todo')
    expect(labels()).toEqual(['待办列表'])
    await act(async () => void editorOf().commands.clearContent())
    await typeAtEnd('/zzz')
    expect(labels()).toEqual([])
    expect(menu()!.textContent).toContain(t.slash.empty)
  })

  it('moves with the arrow keys, round and round', async () => {
    await openPage('')
    await typeAtEnd('/bt')
    expect(selected()).toBe(0)
    const down = await key('ArrowDown')
    expect(down.defaultPrevented).toBe(true)
    expect(selected()).toBe(1)
    await key('ArrowUp')
    await key('ArrowUp')
    expect(selected()).toBe(3)
    await key('ArrowDown')
    expect(selected()).toBe(0)
  })

  it('chooses with Enter, which takes the typed text away', async () => {
    await openPage('')
    await typeAtEnd('/h2')
    const enter = await key('Enter')
    expect(enter.defaultPrevented).toBe(true)
    expect(menu()).toBeNull()
    expect(markdown()).toBe('##')
    await typeAtEnd('小标题')
    expect(markdown()).toBe('## 小标题')
  })

  it('chooses with Tab and with a click on a row', async () => {
    await openPage('')
    await typeAtEnd('/rw')
    const tab = await key('Tab')
    expect(tab.defaultPrevented).toBe(true)
    expect(editorOf().isActive('taskList')).toBe(true)
    await act(async () => void editorOf().commands.clearContent())
    await act(async () => void editorOf().chain().setParagraph().run())
    await typeAtEnd('/yy')
    await click(options()[0])
    expect(editorOf().isActive('blockquote')).toBe(true)
  })

  it('does not take Enter when nothing matches, so the line is split as usual', async () => {
    await openPage('')
    await typeAtEnd('/zzz')
    await key('Enter')
    expect(editorOf().getJSON().content).toHaveLength(2)
  })

  it('is one undo step: Undo brings the typed text back', async () => {
    await openPage('')
    await typeAtEnd('/h1')
    await key('Enter')
    expect(editorOf().isActive('heading')).toBe(true)
    await act(async () => void editorOf().commands.undo())
    expect(editorOf().isActive('heading')).toBe(false)
    expect(text()).toBe('/h1')
  })

  it('hands over to the page picker with "Link to a page"', async () => {
    await openPage('')
    await typeAtEnd('/ljym')
    expect(labels()).toEqual(['链接到页面'])
    await key('Enter')
    expect(menu()).toBeNull()
    expect(text()).toBe('[[')
    await settle(() => document.querySelector('[data-testid="page-link-picker"]') !== null, 'the page picker')
  })
})

describe('closing', () => {
  it('Esc closes it and keeps the text, and it is not offered again at that spot', async () => {
    await openPage('')
    await typeAtEnd('/h')
    const esc = await key('Escape')
    expect(esc.defaultPrevented).toBe(true)
    expect(menu()).toBeNull()
    await typeAtEnd('e')
    expect(menu()).toBeNull()
    expect(text()).toBe('/he')
    // Another slash asks again.
    await typeAtEnd(' /')
    expect(menu()).not.toBeNull()
  })

  it('a space closes it, and Enter is the editor again', async () => {
    await openPage('')
    await typeAtEnd('/h')
    await typeAtEnd(' ')
    expect(menu()).toBeNull()
    await key('Enter')
    expect(editorOf().getJSON().content).toHaveLength(2)
  })

  it('closes when the cursor leaves it', async () => {
    await openPage('正文')
    await typeAtEnd(' /h')
    await act(async () => void editorOf().commands.setTextSelection(1))
    expect(menu()).toBeNull()
  })

  it('a menu opened by a + button takes its slash away when it is closed with nothing typed', async () => {
    await openPage('正文')
    await act(async () => {
      editorOf().commands.focus('end')
      openSlashMenu(editorOf())
    })
    expect(menu()).not.toBeNull()
    expect(slashOf(editorOf()).trigger?.origin).toBe('button')
    expect(text()).toBe('正文 /')
    await key('Escape')
    await act(async () => void (await Promise.resolve()))
    expect(menu()).toBeNull()
    expect(text()).toBe('正文 ')
  })

  it('a menu opened by a + button keeps what was typed after the slash', async () => {
    await openPage('')
    await act(async () => {
      editorOf().commands.focus('end')
      openSlashMenu(editorOf())
    })
    await typeAtEnd('h')
    await key('Escape')
    await act(async () => void (await Promise.resolve()))
    expect(text()).toBe('/h')
  })

  it('a typed slash is kept when it is closed with Esc', async () => {
    await openPage('')
    await typeAtEnd('/')
    await key('Escape')
    await act(async () => void (await Promise.resolve()))
    expect(text()).toBe('/')
  })
})

describe('an input method', () => {
  it('does not open while composing, and opens when the composition ends', async () => {
    await openPage('')
    await composition('compositionstart')
    await typeAtEnd('/')
    expect(editorOf().view.composing).toBe(true)
    expect(menu()).toBeNull()
    await composition('compositionend')
    expect(menu()).not.toBeNull()
  })

  it('follows the letters composed after the slash once it is open', async () => {
    await openPage('')
    await typeAtEnd('/')
    await composition('compositionstart')
    await typeAtEnd('he')
    expect(labels()).toContain('标题 1')
    expect(labels()).not.toContain('今天的日期')
    expect(editorOf().view.composing).toBe(true)
  })

  it('leaves its keys alone while composing', async () => {
    await openPage('')
    await typeAtEnd('/h')
    await composition('compositionstart')
    const enter = await key('Enter', { keyCode: 229, isComposing: true } as KeyboardEventInit)
    expect(enter.defaultPrevented).toBe(false)
    expect(editorOf().isActive('heading')).toBe(false)
    expect(menu()).not.toBeNull()
  })

  it('a choice made while composing waits for the end of the composition', async () => {
    await openPage('')
    await typeAtEnd('/h1')
    await composition('compositionstart')
    await click(options()[0])
    expect(editorOf().isActive('heading')).toBe(false)
    await composition('compositionend')
    expect(editorOf().isActive('heading')).toBe(true)
  })
})

describe('what a screen reader is told', () => {
  it('the editor says it has a list open, which row is chosen, and the list announces its size', async () => {
    await openPage('')
    const dom = () => editorOf().view.dom
    expect(dom().getAttribute('aria-expanded')).toBeNull()
    await typeAtEnd('/bt')
    const list = menu()!.querySelector('[role="listbox"]')!
    expect(list.getAttribute('aria-label')).toBe(t.slash.label)
    expect(dom().getAttribute('aria-expanded')).toBe('true')
    expect(dom().getAttribute('aria-controls')).toBe(list.id)
    expect(dom().getAttribute('aria-autocomplete')).toBe('list')
    expect(dom().getAttribute('aria-haspopup')).toBe('listbox')
    expect(dom().getAttribute('aria-activedescendant')).toBe(options()[0].id)
    await key('ArrowDown')
    expect(dom().getAttribute('aria-activedescendant')).toBe(options()[1].id)
    expect(menu()!.querySelector('[role="status"]')!.textContent).toBe(t.slash.count(4, '标题 2'))
    await key('Escape')
    expect(dom().getAttribute('aria-expanded')).toBeNull()
    expect(dom().getAttribute('aria-controls')).toBeNull()
    expect(dom().getAttribute('aria-activedescendant')).toBeNull()
  })
})

describe('uploading a picture as it is', () => {
  const tick = () => menu()?.querySelector<HTMLElement>('[role="checkbox"]') ?? null

  it('is ticked where a picture can be chosen: the preference changes, the list stays open and the focus in the text', async () => {
    await openPage('正文')
    await typeAtEnd(' /')
    await settle(() => menu() !== null, 'the menu')
    expect(labels()).toContain('图片')
    expect(tick()!.textContent).toBe(t.files.keepOriginal)
    expect(tick()!.getAttribute('aria-checked')).toBe('false')
    // A press on it does not take the focus from the text.
    const down = new MouseEvent('mousedown', { bubbles: true, cancelable: true })
    tick()!.dispatchEvent(down)
    expect(down.defaultPrevented).toBe(true)
    await click(tick()!)
    expect(getUploadOriginal()).toBe(true)
    expect(tick()!.getAttribute('aria-checked')).toBe('true')
    expect(menu()).not.toBeNull()
    expect(text()).toBe('正文 /')
    await click(tick()!)
    expect(getUploadOriginal()).toBe(false)
  })

  it('shows what the settings say, and is not there when the list has no picture in it', async () => {
    setUploadOriginal(true)
    await openPage('正文')
    await typeAtEnd(' /')
    await settle(() => menu() !== null, 'the menu')
    expect(tick()!.getAttribute('aria-checked')).toBe('true')
    await typeAtEnd('bt')
    expect(labels()).not.toContain('图片')
    expect(tick()).toBeNull()
  })
})

describe('the hint of an empty line', () => {
  const hint = () => bodyEl().querySelector('p.is-empty')?.getAttribute('data-placeholder')

  it('says what the page is for while it is empty, and how to insert on the empty line of a page with text', async () => {
    await openPage('')
    await act(async () => void editorOf().commands.focus('end'))
    expect(hint()).toBe(t.editor.bodyPlaceholder)
    await typeAtEnd('正文')
    await act(async () => void editorOf().commands.splitBlock())
    expect(hint()).toBe(t.slash.placeholder)
  })

  it('has none in a table cell', async () => {
    await openPage('| 甲 | 乙 |\n| - | - |\n|  |  |\n')
    await act(async () => void editorOf().commands.focus('end'))
    expect(hint() ?? '').toBe('')
  })

  it('has none in a cell of a page that is one new table, which has no text and counts as empty', async () => {
    await openPage('')
    await act(async () => void editorOf().chain().focus().insertTable({ rows: 2, cols: 3, withHeaderRow: true }).run())
    expect(editorOf().isEmpty).toBe(true)
    expect(bodyEl().querySelector('td p, th p')).not.toBeNull()
    const hints = [...bodyEl().querySelectorAll('[data-placeholder]')].map((p) => p.getAttribute('data-placeholder'))
    expect(hints.filter(Boolean)).toEqual([])
  })
})
