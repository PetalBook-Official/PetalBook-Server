// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import type { Editor } from '@tiptap/core'
import type { Transaction } from '@tiptap/pm/state'
import { docToMarkdown, markdownToDoc, type DocJSON } from '@/markdown'
import { destroyEditors } from '@/testing/editors'
import { cursorIn, markdownOf, pageEditor } from '../pageTestKit'
import {
  addBlockAfter,
  blockAt,
  canMove,
  deleteBlock,
  dropGaps,
  duplicateBlock,
  moveBlock,
  moveBlockTo,
  selectedBlock,
  type Block,
} from './blockOps'

afterEach(destroyEditors)

// The block that holds the text, with the cursor put in it.
function at(editor: Editor, text: string): Block {
  cursorIn(editor, text)
  return selectedBlock(editor.state)!
}
// Runs a block operation as one transaction, as the handle does.
function run(editor: Editor, op: (tr: Transaction) => boolean): boolean {
  const tr = editor.state.tr
  const done = op(tr)
  if (done) editor.view.dispatch(tr)
  return done
}
const roundTrips = (editor: Editor) => {
  const md = markdownOf(editor)
  expect(docToMarkdown(markdownToDoc(md) as DocJSON)).toBe(md)
}

describe('which blocks there are', () => {
  it('a child of the document, or an item of a list at any depth', () => {
    const editor = pageEditor('段落\n\n- 甲\n  - 乙\n    - 丙\n')
    expect(at(editor, '段落')).toMatchObject({ kind: 'top' })
    expect(at(editor, '甲').node.type.name).toBe('listItem')
    expect(at(editor, '乙').kind).toBe('item')
    const deep = at(editor, '丙')
    expect(deep.kind).toBe('item')
    expect(deep.node.textContent).toBe('丙')
  })

  it('the whole quote or table, not what is in it', () => {
    const editor = pageEditor('> 引用\n\n| 甲 | 乙 |\n| - | - |\n| 1 | 2 |\n\n> - 里面\n')
    expect(at(editor, '引用').node.type.name).toBe('blockquote')
    expect(at(editor, '1').node.type.name).toBe('table')
    expect(at(editor, '里面').node.type.name).toBe('blockquote')
  })

  it('none for a footnote definition', () => {
    const editor = pageEditor('正文[^1]\n\n[^1]: 注释\n')
    cursorIn(editor, '注释')
    expect(selectedBlock(editor.state)).toBeNull()
    expect(blockAt(editor.state.doc.resolve(editor.state.doc.content.size - 1))).toBeNull()
  })
})

describe('moving by one place', () => {
  it('moves a top-level block up and down', () => {
    const editor = pageEditor('甲\n\n乙\n\n丙\n')
    expect(run(editor, (tr) => moveBlock(tr, at(editor, '乙'), -1))).toBe(true)
    expect(markdownOf(editor)).toBe('乙\n\n甲\n\n丙\n')
    expect(run(editor, (tr) => moveBlock(tr, selectedBlock(editor.state)!, 1))).toBe(true)
    expect(run(editor, (tr) => moveBlock(tr, selectedBlock(editor.state)!, 1))).toBe(true)
    expect(markdownOf(editor)).toBe('甲\n\n丙\n\n乙\n')
    roundTrips(editor)
  })

  it('keeps the cursor in the block, at the same place in it', () => {
    const editor = pageEditor('甲\n\n乙乙乙\n')
    cursorIn(editor, '乙')
    editor.commands.setTextSelection(editor.state.selection.from + 1)
    const before = editor.state.selection.from
    run(editor, (tr) => moveBlock(tr, selectedBlock(editor.state)!, -1))
    const { $from } = editor.state.selection
    expect($from.parent.textContent).toBe('乙乙乙')
    expect($from.parentOffset).toBe(before - 1 - 3)
  })

  it('moves the items of a list, and task items with their state', () => {
    const editor = pageEditor('- a\n- b\n- c\n\n- [ ] x\n- [x] y\n')
    run(editor, (tr) => moveBlock(tr, at(editor, 'b'), 1))
    expect(markdownOf(editor)).toBe('- a\n- c\n- b\n\n* [ ] x\n* [x] y\n')
    run(editor, (tr) => moveBlock(tr, at(editor, 'y'), -1))
    expect(markdownOf(editor)).toBe('- a\n- c\n- b\n\n* [x] y\n* [ ] x\n')
    roundTrips(editor)
  })

  it('moves an item with what is nested in it, and only within its own list', () => {
    const editor = pageEditor('- a\n  - a1\n  - a2\n- b\n')
    run(editor, (tr) => moveBlock(tr, at(editor, 'a2'), -1))
    expect(markdownOf(editor)).toBe('- a\n  - a2\n  - a1\n- b\n')
    // The first item of a sublist does not leave it.
    expect(canMove(editor.state.doc, at(editor, 'a2'), -1)).toBe(false)
    run(editor, (tr) => moveBlock(tr, at(editor, 'a'), 1))
    expect(markdownOf(editor)).toBe('- b\n- a\n  - a2\n  - a1\n')
    roundTrips(editor)
  })

  it('does not move past the ends, and not past the footnotes', () => {
    const editor = pageEditor('甲[^1]\n\n乙\n\n[^1]: 注释\n')
    expect(canMove(editor.state.doc, at(editor, '甲'), -1)).toBe(false)
    expect(run(editor, (tr) => moveBlock(tr, at(editor, '甲'), -1))).toBe(false)
    expect(canMove(editor.state.doc, at(editor, '乙'), 1)).toBe(false)
    expect(run(editor, (tr) => moveBlock(tr, at(editor, '乙'), 1))).toBe(false)
    expect(markdownOf(editor)).toBe('甲[^1]\n\n乙\n\n[^1]: 注释\n')
  })

  it('moves a block that holds a footnote reference, and the footnote stays', () => {
    const editor = pageEditor('甲[^1]\n\n乙\n\n[^1]: 注释\n')
    run(editor, (tr) => moveBlock(tr, at(editor, '甲'), 1))
    expect(markdownOf(editor)).toBe('乙\n\n甲[^1]\n\n[^1]: 注释\n')
  })

  it('moves a table, a code block, a rule and raw HTML whole', () => {
    const md = '| 甲 | 乙 |\n| - | - |\n| 1 | 2 |\n\n```js\nlet a = 1\n```\n\n---\n\n<div>原样</div>\n\n尾\n'
    const editor = pageEditor(md)
    const before = editor.getJSON().content!
    const types = () => editor.getJSON().content!.map((n) => n.type)
    expect(types()).toEqual(['table', 'codeBlock', 'horizontalRule', 'rawBlock', 'paragraph'])
    run(editor, (tr) => moveBlock(tr, at(editor, 'let a'), -1))
    run(editor, (tr) => moveBlock(tr, at(editor, '尾'), -1))
    expect(types()).toEqual(['codeBlock', 'table', 'horizontalRule', 'paragraph', 'rawBlock'])
    // Nothing of them changed in the move.
    const after = editor.getJSON().content!
    expect(after[0]).toEqual(before[1])
    expect(after[1]).toEqual(before[0])
    expect(after[4]).toEqual(before[3])
    roundTrips(editor)
  })

  it('is one step of Undo', () => {
    const editor = pageEditor('甲\n\n乙\n\n丙\n')
    run(editor, (tr) => moveBlock(tr, at(editor, '乙'), -1))
    run(editor, (tr) => moveBlock(tr, selectedBlock(editor.state)!, 1))
    run(editor, (tr) => moveBlock(tr, selectedBlock(editor.state)!, 1))
    expect(markdownOf(editor)).toBe('甲\n\n丙\n\n乙\n')
    editor.commands.undo()
    expect(markdownOf(editor)).toBe('甲\n\n乙\n\n丙\n')
    editor.commands.undo()
    expect(markdownOf(editor)).toBe('乙\n\n甲\n\n丙\n')
  })
})

describe('lists that meet', () => {
  it('stay two lists when a block between them moves away, as they are in the file', () => {
    const editor = pageEditor('- x\n\n段\n\n- y\n')
    run(editor, (tr) => moveBlock(tr, at(editor, '段'), 1))
    expect(markdownOf(editor)).toBe('- x\n\n* y\n\n段\n')
    expect(editor.state.doc.childCount).toBe(3)
    roundTrips(editor)
    editor.commands.undo()
    expect(markdownOf(editor)).toBe('- x\n\n段\n\n- y\n')
  })

  it('stay two lists when the block lands against one', () => {
    const editor = pageEditor('- x\n\n段\n\n- y\n')
    run(editor, (tr) => moveBlock(tr, at(editor, '段'), -1))
    expect(markdownOf(editor)).toBe('段\n\n- x\n\n* y\n')
    roundTrips(editor)
  })

  it('keep their own numbering', () => {
    const editor = pageEditor('3. a\n\n段\n\n1. b\n')
    run(editor, (tr) => moveBlock(tr, at(editor, '段'), 1))
    expect(markdownOf(editor)).toBe('3. a\n\n1) b\n\n段\n')
    roundTrips(editor)
  })

  it('are not joined when a separator between them is moved away either', () => {
    const editor = pageEditor('3. a\n\n<!-- -->\n\n1. b\n\n尾\n')
    const gaps = dropGaps(editor.state.doc, {
      pos: editor.state.doc.child(0).nodeSize,
      node: editor.state.doc.child(1),
      kind: 'top',
    })
    run(editor, (tr) =>
      moveBlockTo(
        tr,
        { pos: editor.state.doc.child(0).nodeSize, node: editor.state.doc.child(1), kind: 'top' },
        gaps[gaps.length - 1],
      ),
    )
    expect(markdownOf(editor)).toBe('3. a\n\n1) b\n\n尾\n\n<!-- -->\n')
    roundTrips(editor)
  })
})

describe('moving to a place', () => {
  const top = (editor: Editor, text: string, gap: number) => run(editor, (tr) => moveBlockTo(tr, at(editor, text), gap))

  it('lists the gaps between the blocks, not where the block is and not after the footnotes', () => {
    const editor = pageEditor('甲\n\n乙\n\n丙\n\n[^1]: 注\n')
    const doc = editor.state.doc
    const gaps = dropGaps(doc, at(editor, '乙'))
    // 甲 乙 丙: the gaps are 0, 甲|乙, 乙|丙 and 丙|注; the two next to 乙 change nothing.
    const sizes = [0, 1, 2, 3].map((i) =>
      i === 0 ? 0 : [...Array(i).keys()].reduce((n, k) => n + doc.child(k).nodeSize, 0),
    )
    expect(gaps).toEqual([sizes[0], sizes[3]])
  })

  it('moves a top-level block down and up', () => {
    const editor = pageEditor('甲\n\n乙\n\n丙\n')
    const gaps = dropGaps(editor.state.doc, at(editor, '甲'))
    expect(top(editor, '甲', gaps[gaps.length - 1])).toBe(true)
    expect(markdownOf(editor)).toBe('乙\n\n丙\n\n甲\n')
    expect(top(editor, '甲', 0)).toBe(true)
    expect(markdownOf(editor)).toBe('甲\n\n乙\n\n丙\n')
  })

  it('is one step of Undo, and does not join the lists it leaves side by side', () => {
    const editor = pageEditor('- x\n\n段\n\n- y\n\n尾\n')
    const gaps = dropGaps(editor.state.doc, at(editor, '段'))
    top(editor, '段', gaps[gaps.length - 1])
    expect(markdownOf(editor)).toBe('- x\n\n* y\n\n尾\n\n段\n')
    editor.commands.undo()
    expect(markdownOf(editor)).toBe('- x\n\n段\n\n- y\n\n尾\n')
  })

  it('moves a list item into another list, only where an item can be', () => {
    const editor = pageEditor('- a\n- b\n\n段\n\n1. c\n2. d\n')
    const item = at(editor, 'a')
    const gaps = dropGaps(editor.state.doc, item)
    // not between top-level blocks, and not into the other kind of list (an ordered item is fine there as well)
    expect(gaps.every((g) => editor.state.doc.resolve(g).depth === 1)).toBe(true)
    // after d: the end of the ordered list
    const last = gaps[gaps.length - 1]
    run(editor, (tr) => moveBlockTo(tr, item, last))
    expect(markdownOf(editor)).toBe('- b\n\n段\n\n1. c\n2. d\n3. a\n')
    roundTrips(editor)
  })

  it('takes the only item of a list with its list, and leaves nothing empty behind', () => {
    // Each place the item can go; before, a sublist, a task list or a numbered list was left with an empty item.
    const cases: [string, string, string[]][] = [
      ['- a\n  - b\n- c\n', 'b', ['- b\n- a\n- c\n', '- a\n- b\n- c\n', '- a\n- c\n- b\n']],
      ['- [ ] a\n\n段落\n\n- [x] b\n', 'a', ['段落\n\n- [ ] a\n- [x] b\n', '段落\n\n- [x] b\n- [ ] a\n']],
      ['1. a\n\n段落\n\n3. b\n', 'a', ['段落\n\n3. a\n4. b\n', '段落\n\n3. b\n4. a\n']],
    ]
    for (const [md, text, results] of cases) {
      const first = pageEditor(md)
      const gaps = dropGaps(first.state.doc, at(first, text))
      expect(gaps.length, md).toBe(results.length)
      gaps.forEach((gap, i) => {
        const editor = pageEditor(md)
        expect(
          run(editor, (tr) => moveBlockTo(tr, at(editor, text), gap)),
          md,
        ).toBe(true)
        expect(markdownOf(editor), md).toBe(results[i])
        expect(editor.state.selection.$from.parent.textContent).toBe(text)
        roundTrips(editor)
      })
    }
  })

  it('does not put a task item into a plain list', () => {
    const editor = pageEditor('- a\n\n- [ ] t\n')
    // (Its own list has no other place: before and after itself change nothing.)
    expect(dropGaps(editor.state.doc, at(editor, 't'))).toEqual([])
    expect(run(editor, (tr) => moveBlockTo(tr, at(editor, 't'), 1))).toBe(false)
    expect(markdownOf(editor)).toBe('- a\n\n* [ ] t\n')
  })

  it('does not drop an item inside itself', () => {
    const editor = pageEditor('- a\n  - a1\n- b\n')
    const gaps = dropGaps(editor.state.doc, at(editor, 'a'))
    for (const g of gaps) {
      const $g = editor.state.doc.resolve(g)
      expect(Array.from({ length: $g.depth + 1 }, (_, d) => $g.node(d)).includes(at(editor, 'a').node)).toBe(false)
    }
  })

  it('does nothing when the block is not what it was', () => {
    const editor = pageEditor('甲\n\n乙\n\n丙\n')
    const block = at(editor, '甲')
    const gaps = dropGaps(editor.state.doc, block)
    editor.commands.setContent(markdownToDoc('另一页\n\n乙\n\n丙\n'))
    expect(run(editor, (tr) => moveBlockTo(tr, block, gaps[gaps.length - 1]))).toBe(false)
    expect(markdownOf(editor)).toBe('另一页\n\n乙\n\n丙\n')
  })
})

describe('copying and removing', () => {
  it('copies a block right after it, with the cursor in the copy', () => {
    const editor = pageEditor('甲\n\n乙\n')
    run(editor, (tr) => duplicateBlock(tr, at(editor, '甲')))
    expect(markdownOf(editor)).toBe('甲\n\n甲\n\n乙\n')
    expect(editor.state.selection.$from.index(0)).toBe(1)
    editor.commands.undo()
    expect(markdownOf(editor)).toBe('甲\n\n乙\n')
  })

  it('copies a list item with what is under it', () => {
    const editor = pageEditor('- a\n  - a1\n- b\n')
    run(editor, (tr) => duplicateBlock(tr, at(editor, 'a')))
    expect(markdownOf(editor)).toBe('- a\n  - a1\n- a\n  - a1\n- b\n')
  })

  it('removes a block, in one step of Undo', () => {
    const editor = pageEditor('甲\n\n乙\n\n丙\n')
    run(editor, (tr) => deleteBlock(tr, at(editor, '乙')))
    expect(markdownOf(editor)).toBe('甲\n\n丙\n')
    editor.commands.undo()
    expect(markdownOf(editor)).toBe('甲\n\n乙\n\n丙\n')
  })

  it('leaves an empty paragraph in place of the last block', () => {
    const editor = pageEditor('唯一\n')
    run(editor, (tr) => deleteBlock(tr, at(editor, '唯一')))
    expect(editor.state.doc.childCount).toBe(1)
    expect(editor.state.doc.child(0).type.name).toBe('paragraph')
    expect(editor.state.doc.textContent).toBe('')
    // Footnotes at the end are not blocks to keep: it is still the last.
    const withNote = pageEditor('甲[^1]\n\n[^1]: 注\n')
    run(withNote, (tr) => deleteBlock(tr, at(withNote, '甲')))
    expect(withNote.state.doc.child(0).type.name).toBe('paragraph')
    expect(withNote.state.doc.child(0).textContent).toBe('')
  })

  it('removes a list with its last item, an item of a sublist, and one of several items', () => {
    const editor = pageEditor('段\n\n- 独\n')
    run(editor, (tr) => deleteBlock(tr, at(editor, '独')))
    expect(markdownOf(editor)).toBe('段\n')
    const nested = pageEditor('- a\n  - a1\n- b\n')
    run(nested, (tr) => deleteBlock(tr, at(nested, 'a1')))
    expect(markdownOf(nested)).toBe('- a\n- b\n')
    run(nested, (tr) => deleteBlock(tr, at(nested, 'b')))
    expect(markdownOf(nested)).toBe('- a\n')
    run(nested, (tr) => deleteBlock(tr, at(nested, 'a')))
    expect(nested.state.doc.child(0).type.name).toBe('paragraph')
  })

  it('adds an empty paragraph after a block, or an empty item after an item', () => {
    const editor = pageEditor('甲\n\n- a\n  - a1\n- b\n')
    run(editor, (tr) => addBlockAfter(tr, at(editor, '甲'), '/'))
    expect(markdownOf(editor)).toBe('甲\n\n/\n\n- a\n  - a1\n- b\n')
    expect(editor.state.selection.$from.parent.textContent).toBe('/')
    expect(editor.state.selection.$from.parentOffset).toBe(1)
    run(editor, (tr) => addBlockAfter(tr, at(editor, 'a'), '/'))
    expect(markdownOf(editor)).toBe('甲\n\n/\n\n- a\n  - a1\n- /\n- b\n')
  })
})
