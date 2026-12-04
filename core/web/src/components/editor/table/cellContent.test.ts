// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import type { Editor } from '@tiptap/core'
import { docToMarkdown, markdownToDoc, type DocJSON } from '@/markdown'
import { makeEditor, paste, typeText } from '@/markdown/testTyping'
import { destroyEditors } from '@/testing/editors'
import { PlainTextPaste } from '../paste'
import { cursorIn, pageExtensions } from '../pageTestKit'

// A Markdown table cell is one line of inline content. Whatever is typed, pressed or pasted in a cell, what is left
// is a page that can be saved, with the text still in it; outside a table the same inputs still do what they do.

afterEach(destroyEditors)

const TABLE = '| 甲 | 乙 |\n| - | - |\n| 格 | 2 |\n'

const editorOf = (md: string) => makeEditor(markdownToDoc(md), [...pageExtensions(), PlainTextPaste])
const save = (editor: Editor) => docToMarkdown(editor.getJSON() as DocJSON)

// The cursor at the start of the cell 格 (or of the paragraph 格 outside a table).
function atStart(editor: Editor) {
  cursorIn(editor, '格')
  editor.commands.setTextSelection(editor.state.selection.from - 1)
  editor.commands.focus()
}

const cellText = (editor: Editor) => {
  let text: string | null = null
  editor.state.doc.descendants((node) => {
    if (text === null && node.type.name === 'tableCell' && node.textContent.includes('格')) text = node.textContent
    return text === null
  })
  return text
}

// Everything in a cell is a paragraph of inline content.
function cellsHoldOnlyText(editor: Editor) {
  editor.state.doc.descendants((node) => {
    if (node.type.name === 'tableCell' || node.type.name === 'tableHeader')
      node.forEach((child) => expect(child.type.name).toBe('paragraph'))
    return true
  })
}

const TYPED = ['- ', '* ', '+ ', '1. ', '[ ] ', '- [ ] ', '> ', '---', '# ', '## ', '```js ']
const KEYS = ['Mod-Shift-7', 'Mod-Shift-8', 'Mod-Shift-9', 'Mod-Shift-b', 'Mod-Alt-1', 'Mod-Alt-2', 'Mod-Alt-c']
const PASTED = [
  { html: '<ul><li>一</li><li>二</li></ul>', text: ['一', '二'] },
  { html: '<ol><li><p>一</p><ul><li>深</li></ul></li></ol>', text: ['一', '深'] },
  { html: '<h2>标题</h2>', text: ['标题'] },
  { html: '<blockquote><p>引用</p></blockquote>', text: ['引用'] },
  { html: '<p>前</p><hr><pre><code>代码</code></pre>', text: ['前', '代码'] },
]

describe('in a table cell', () => {
  for (const typed of TYPED) {
    it(`typing ${JSON.stringify(typed)} leaves text that saves`, () => {
      const editor = editorOf(TABLE)
      atStart(editor)
      typeText(editor, typed)
      cellsHoldOnlyText(editor)
      expect(cellText(editor)).toBe(`${typed}格`)
      expect(() => save(editor)).not.toThrow()
      expect(markdownToDoc(save(editor)).content).toHaveLength(1)
    })
  }

  for (const key of KEYS) {
    it(`${key} changes nothing and the page saves`, () => {
      const editor = editorOf(TABLE)
      atStart(editor)
      const before = save(editor)
      editor.commands.keyboardShortcut(key)
      cellsHoldOnlyText(editor)
      expect(save(editor)).toBe(before)
    })
  }

  for (const { html, text } of PASTED) {
    it(`pasting ${html} keeps its text in the cell, and the page saves`, () => {
      const editor = editorOf(TABLE)
      atStart(editor)
      paste(editor, { html, text: text.join('\n') })
      cellsHoldOnlyText(editor)
      for (const s of text) expect(cellText(editor)).toContain(s)
      expect(cellText(editor)).toContain('格')
      expect(() => save(editor)).not.toThrow()
      expect(markdownToDoc(save(editor)).content).toHaveLength(1)
    })
  }

  it('a table pasted into a table is still put in as cells', () => {
    const editor = editorOf(TABLE)
    atStart(editor)
    paste(editor, { html: '<table><tr><td>新</td></tr></table>', text: '新' })
    cellsHoldOnlyText(editor)
    expect(cellText(editor)).toBeNull()
    expect(save(editor)).toContain('新')
  })

  it('a table with marks, links, images, line breaks and footnotes round-trips unchanged', () => {
    const md =
      '| **粗** *斜* `码` | [链接](https://example.com) ![图](a.png) |\n| :- | -: |\n| 一<br>二 | 注[^1] ~~删~~ |\n\n[^1]: 注释\n'
    const editor = editorOf(md)
    const saved = save(editor)
    expect(saved).toBe(docToMarkdown(markdownToDoc(md)))
    expect(saved).toContain('一<br>二')
    expect(saved).toContain('[^1]')
    expect(docToMarkdown(markdownToDoc(saved))).toBe(saved)
    cellsHoldOnlyText(editor)
  })

  it('Enter makes a second line, saved as <br>', () => {
    const editor = editorOf(TABLE)
    cursorIn(editor, '格')
    editor.commands.setTextSelection(editor.state.selection.from)
    editor.commands.keyboardShortcut('Enter')
    cellsHoldOnlyText(editor)
    expect(save(editor)).toContain('格<br>')
  })
})

describe('outside a table the same inputs still work', () => {
  const expected: Record<string, string> = {
    '- ': '- 格',
    '1. ': '1. 格',
    '[ ] ': '- [ ] 格',
    '> ': '> 格',
    '---': '---\n\n格',
    '# ': '# 格',
  }
  for (const [typed, md] of Object.entries(expected)) {
    it(`typing ${JSON.stringify(typed)}`, () => {
      const editor = editorOf('格\n')
      atStart(editor)
      typeText(editor, typed)
      expect(save(editor).trim()).toBe(md)
    })
  }

  it('Mod-Shift-8, Mod-Alt-1 and a pasted list', () => {
    const list = editorOf('格\n')
    atStart(list)
    list.commands.keyboardShortcut('Mod-Shift-8')
    expect(save(list).trim()).toBe('- 格')
    const heading = editorOf('格\n')
    atStart(heading)
    heading.commands.keyboardShortcut('Mod-Alt-1')
    expect(save(heading).trim()).toBe('# 格')
    const pasted = editorOf('格\n')
    atStart(pasted)
    paste(pasted, { html: '<ul><li>一</li><li>二</li></ul>', text: '一\n二' })
    expect(save(pasted)).toContain('- 一\n- 二')
  })
})
