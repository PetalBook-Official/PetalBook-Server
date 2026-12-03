// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { Editor } from '@tiptap/core'
import { destroyEditors } from '@/testing/editors'
import { insertFootnote } from '../footnote'
import { cursorIn, markdownOf, pageEditor } from '../pageTestKit'
import { insertTable } from '../table/tableOps'
import { availableCommands, COMMANDS, localDate, matchCommands, runCommand, type CommandId } from './commands'

afterEach(destroyEditors)

const ids = (list: { id: CommandId }[]) => list.map((c) => c.id)
const command = (id: CommandId) => COMMANDS.find((c) => c.id === id)!

// A paragraph of 甲 with `/q` typed after it, the cursor at its end; the range is what the menu would replace.
function typed(q: string, markdown = '甲\n') {
  const editor = pageEditor(markdown)
  cursorIn(editor, '甲')
  editor.commands.focus('end')
  const from = editor.state.selection.to
  editor.commands.insertContent(`/${q}`)
  return { editor, range: { from, to: editor.state.selection.to } }
}

describe('finding an item', () => {
  it('filters by English and Chinese label, pinyin initials and Markdown token', () => {
    for (const q of ['bt', '标题', 'h1', '#', 'heading', 'biaoti', 'Heading 1'])
      expect(ids(matchCommands(q)), q).toContain('h1')
    expect(ids(matchCommands('todo'))).toContain('task')
    expect(ids(matchCommands('rw'))).toContain('task')
    expect(ids(matchCommands('[]'))).toContain('task')
    for (const q of ['hr', 'fgx', '---', '分割']) expect(ids(matchCommands(q)), q).toContain('rule')
    expect(ids(matchCommands('xyz-nothing'))).toEqual([])
  })

  it('lists every item for nothing typed, in the order of the menu', () => {
    expect(ids(matchCommands(''))).toEqual(ids(COMMANDS))
    expect(ids(COMMANDS).slice(0, 2)).toEqual(['text', 'h1'])
  })

  it('puts the items with a word that starts with the query before those that only have it inside', () => {
    const found = ids(matchCommands('li'))
    // "link" starts with it; "task list" has it inside (and comes before "link" in the menu)
    expect(found).toContain('task')
    expect(found.indexOf('page')).toBeLessThan(found.indexOf('task'))
    expect(ids(matchCommands('co'))[0]).toBe('code')
  })
})

describe('what is offered where', () => {
  it('lists the items of a plain paragraph, but not "text", which it already is', () => {
    const editor = pageEditor('甲\n')
    cursorIn(editor, '甲')
    expect(ids(availableCommands(editor))).toEqual(ids(COMMANDS).filter((id) => id !== 'text'))
    const heading = pageEditor('# 甲\n')
    cursorIn(heading, '甲')
    // (A list item starts with a paragraph, so a heading cannot be made into one: the toolbar's buttons do nothing there.)
    expect(ids(availableCommands(heading))).toEqual(
      ids(COMMANDS).filter((id) => !['h1', 'bullet', 'ordered', 'task'].includes(id)),
    )
  })

  it('leaves out the file items where the page cannot upload, and the page link where it has no picker', () => {
    const editor = pageEditor('甲\n')
    cursorIn(editor, '甲')
    const found = ids(availableCommands(editor, { files: false, links: false }))
    expect(found).not.toContain('image')
    expect(found).not.toContain('file')
    expect(found).not.toContain('page')
    expect(found).toContain('footnote')
  })

  it('in a table cell offers only inline items', () => {
    const editor = pageEditor('| 甲 | 乙 |\n| - | - |\n| 1 | 2 |\n')
    cursorIn(editor, '1')
    expect(ids(availableCommands(editor)).sort()).toEqual([
      'date',
      'file',
      'footnote',
      'image',
      'imageOriginal',
      'page',
    ])
  })

  it('in a list item does not offer headings, nor the list it already is in', () => {
    const editor = pageEditor('- 甲\n')
    cursorIn(editor, '甲')
    const found = ids(availableCommands(editor))
    for (const h of ['h1', 'h2', 'h3', 'h4'] as const) expect(found).not.toContain(h)
    expect(found).not.toContain('bullet')
    expect(found).toContain('ordered')
    expect(found).toContain('task')
    const ordered = pageEditor('1. 甲\n   - 乙\n')
    cursorIn(ordered, '甲')
    expect(ids(availableCommands(ordered))).not.toContain('ordered')
    // The nearest list is the one it is in.
    cursorIn(ordered, '乙')
    expect(ids(availableCommands(ordered))).not.toContain('bullet')
    expect(ids(availableCommands(ordered))).toContain('ordered')
    const task = pageEditor('- [ ] 甲\n')
    cursorIn(task, '甲')
    expect(ids(availableCommands(task))).not.toContain('task')
  })

  it('in a quote does not offer the quote, and in a heading not that heading', () => {
    const quote = pageEditor('> 甲\n')
    cursorIn(quote, '甲')
    expect(ids(availableCommands(quote))).not.toContain('quote')
    const heading = pageEditor('## 甲\n')
    cursorIn(heading, '甲')
    const found = ids(availableCommands(heading))
    expect(found).not.toContain('h2')
    expect(found).toContain('h1')
  })

  it('in a code block offers nothing to write inline, and no footnote', () => {
    const editor = pageEditor('```\ncode\n```\n')
    editor.commands.setTextSelection(3)
    const found = ids(availableCommands(editor))
    expect(found).not.toContain('footnote')
    expect(found).not.toContain('date')
  })
})

describe('what an item does', () => {
  // The same change through the command the toolbar has: the menu only finds it.
  const same = (id: CommandId, reference: (e: Editor) => void) => {
    const { editor, range } = typed('x', id === 'text' ? '# 甲\n' : '甲\n')
    expect(runCommand(editor, command(id), range)).toBe(true)
    const expected = pageEditor(id === 'text' ? '# 甲\n' : '甲\n')
    cursorIn(expected, '甲')
    expected.commands.focus('end')
    reference(expected)
    expect(markdownOf(editor)).toBe(markdownOf(expected))
  }

  it.each([
    ['text', (e: Editor) => e.chain().focus().setParagraph().run()],
    ['h1', (e: Editor) => e.chain().focus().setHeading({ level: 1 }).run()],
    ['h2', (e: Editor) => e.chain().focus().setHeading({ level: 2 }).run()],
    ['h3', (e: Editor) => e.chain().focus().setHeading({ level: 3 }).run()],
    ['h4', (e: Editor) => e.chain().focus().setHeading({ level: 4 }).run()],
    ['bullet', (e: Editor) => e.chain().focus().toggleBulletList().run()],
    ['ordered', (e: Editor) => e.chain().focus().toggleOrderedList().run()],
    ['task', (e: Editor) => e.chain().focus().toggleTaskList().run()],
    ['quote', (e: Editor) => e.chain().focus().toggleBlockquote().run()],
    ['code', (e: Editor) => e.chain().focus().toggleCodeBlock().run()],
    ['rule', (e: Editor) => e.chain().focus().setHorizontalRule().run()],
    ['table', (e: Editor) => insertTable(e, 3, 2)],
    ['footnote', (e: Editor) => insertFootnote(e)],
  ] as [CommandId, (e: Editor) => void][])('every item maps to an existing command: %s', (id, reference) => {
    same(id, reference)
  })

  it('writes today as plain text, in the local date', () => {
    const { editor, range } = typed('d')
    runCommand(editor, command('date'), range)
    expect(markdownOf(editor)).toBe(`甲${localDate()}\n`)
    expect(localDate(new Date(2026, 0, 5))).toBe('2026-01-05')
  })

  it('opens the page picker by writing its brackets', () => {
    const { editor, range } = typed('p')
    runCommand(editor, command('page'), range)
    expect(editor.state.doc.textContent).toBe('甲[[')
  })

  it('takes the typed text away and opens the file pickers', () => {
    for (const id of ['image', 'imageOriginal', 'file'] as const) {
      const { editor, range } = typed('i')
      const env = { pickImage: vi.fn(), pickFile: vi.fn() }
      expect(runCommand(editor, command(id), range, env)).toBe(true)
      expect(editor.state.doc.textContent).toBe('甲')
      expect(env[id === 'file' ? 'pickFile' : 'pickImage']).toHaveBeenCalledOnce()
    }
    // An image as it is, or compressed: the picker is told which.
    const env = { pickImage: vi.fn(), pickFile: vi.fn() }
    const a = typed('i')
    runCommand(a.editor, command('image'), a.range, env)
    const b = typed('i')
    runCommand(b.editor, command('imageOriginal'), b.range, env)
    expect(env.pickImage.mock.calls.slice(-2)).toEqual([[false], [true]])
    expect(ids(matchCommands('原图'))).toEqual(['imageOriginal'])
    expect(ids(matchCommands('original'))[0]).toBe('imageOriginal')
    // Nothing to open them with: nothing is done.
    const { editor, range } = typed('i')
    expect(runCommand(editor, command('image'), range, {})).toBe(false)
    expect(editor.state.doc.textContent).toBe('甲/i')
  })

  it('leaves the typed text alone when the item cannot be done there', () => {
    // A heading in a list item, the list it is already in, a quote in a quote.
    const cases: [string, CommandId][] = [
      ['- 甲\n', 'h1'],
      ['- 甲\n', 'bullet'],
      ['> 甲\n', 'quote'],
    ]
    for (const [md, id] of cases) {
      const { editor, range } = typed('x', md)
      const before = markdownOf(editor)
      expect(runCommand(editor, command(id), range), `${md} ${id}`).toBe(false)
      expect(markdownOf(editor), `${md} ${id}`).toBe(before)
    }
  })

  it('replaces what was typed as one step of Undo, and Undo brings the typed text back, not less', () => {
    for (const id of ['h1', 'table', 'footnote', 'date', 'quote'] as const) {
      const { editor, range } = typed('x')
      runCommand(editor, command(id), range)
      editor.commands.undo()
      expect(markdownOf(editor), id).toBe('甲/x\n')
    }
  })
})
