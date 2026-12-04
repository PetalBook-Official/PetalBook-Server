// @vitest-environment jsdom
import { afterEach, beforeAll, describe, expect, it } from 'vitest'
import { Editor } from '@tiptap/core'
import { createExtensions, markdownToDoc } from '@/markdown'
import { destroyEditors, trackEditor } from '@/testing/editors'
import { cursorIn, markdownOf } from '../pageTestKit'
import { blockAt, selectedBlock } from './blockOps'
import { BLOCK_MIME, BlockHandle, blockHandleOf, endBlockDrag, startBlockDrag } from './BlockHandle'

afterEach(destroyEditors)
// jsdom has no layout to ask what is under a point; the drop cursor and ProseMirror ask.
beforeAll(() => {
  document.elementFromPoint ??= () => null
})

function editorWith(markdown: string): Editor {
  return trackEditor(
    new Editor({
      element: document.createElement('div'),
      extensions: [...createExtensions({ linkOpensOnClick: false }), BlockHandle],
      content: markdownToDoc(markdown),
    }),
  )
}
const key = (editor: Editor, init: KeyboardEventInit) => {
  const event = new KeyboardEvent('keydown', { bubbles: true, cancelable: true, ...init })
  editor.view.dom.dispatchEvent(event)
  return event
}
const blockOf = (editor: Editor, text: string) => {
  cursorIn(editor, text)
  return selectedBlock(editor.state)!
}
// A drag event as the browser makes it, which jsdom has no class for.
function dragEvent(type: 'dragover' | 'drop', types: string[] = [BLOCK_MIME]) {
  const event = new Event(type, { bubbles: true, cancelable: true })
  const data = { files: [], types, getData: () => '', dropEffect: 'none' }
  Object.assign(event, { dataTransfer: data, clientX: 0, clientY: 0 })
  return { event, data }
}

describe('the keys', () => {
  it('Mod-Shift-ArrowUp and -ArrowDown move the block with the cursor, and say so', () => {
    const editor = editorWith('甲\n\n乙\n\n丙\n')
    cursorIn(editor, '乙')
    const up = key(editor, { key: 'ArrowUp', ctrlKey: true, shiftKey: true })
    expect(up.defaultPrevented).toBe(true)
    expect(markdownOf(editor)).toBe('乙\n\n甲\n\n丙\n')
    expect(blockHandleOf(editor).state.message).toContain('已上移')
    key(editor, { key: 'ArrowDown', ctrlKey: true, shiftKey: true })
    key(editor, { key: 'ArrowDown', ctrlKey: true, shiftKey: true })
    expect(markdownOf(editor)).toBe('甲\n\n丙\n\n乙\n')
    // At the end it does nothing, and the browser does not select either.
    const down = key(editor, { key: 'ArrowDown', ctrlKey: true, shiftKey: true })
    expect(down.defaultPrevented).toBe(true)
    expect(markdownOf(editor)).toBe('甲\n\n丙\n\n乙\n')
  })

  it('the item with the cursor moves inside its list', () => {
    const editor = editorWith('- a\n- b\n')
    cursorIn(editor, 'b')
    key(editor, { key: 'ArrowUp', ctrlKey: true, shiftKey: true })
    expect(markdownOf(editor)).toBe('- b\n- a\n')
  })

  it('are not taken in a footnote, or in a page that cannot be written', () => {
    const editor = editorWith('甲[^1]\n\n[^1]: 注\n')
    cursorIn(editor, '注')
    expect(key(editor, { key: 'ArrowUp', ctrlKey: true, shiftKey: true }).defaultPrevented).toBe(false)
    expect(key(editor, { key: '/', ctrlKey: true }).defaultPrevented).toBe(false)
    cursorIn(editor, '甲')
    editor.setEditable(false)
    expect(key(editor, { key: 'ArrowDown', ctrlKey: true, shiftKey: true }).defaultPrevented).toBe(false)
    expect(markdownOf(editor)).toBe('甲[^1]\n\n[^1]: 注\n')
  })

  it('Mod-/ asks for the menu of the block with the cursor', () => {
    const editor = editorWith('甲\n')
    cursorIn(editor, '甲')
    expect(blockHandleOf(editor).state.menu).toBeNull()
    const event = key(editor, { key: '/', ctrlKey: true })
    expect(event.defaultPrevented).toBe(true)
    expect(blockHandleOf(editor).state.menu).toBe('keyboard')
  })
})

describe('dragging a block', () => {
  it('draws the line where it would land, and no other drop cursor', () => {
    const editor = editorWith('甲\n\n乙\n\n丙\n')
    startBlockDrag(editor, blockOf(editor, '丙'))
    // Something listening on the editor's element after the handle (as the drop cursor does) is not reached.
    let reached = false
    editor.view.dom.addEventListener('dragover', () => (reached = true))
    const { event, data } = dragEvent('dragover')
    editor.view.dom.dispatchEvent(event)
    expect(event.defaultPrevented).toBe(true)
    expect(reached).toBe(false)
    expect(data.dropEffect).toBe('move')
    expect(editor.view.dom.querySelectorAll('.pb-drop-line')).toHaveLength(1)
    expect(editor.view.dom.querySelector('.pb-block-dragging')?.textContent).toBe('丙')
    endBlockDrag(editor)
    expect(editor.view.dom.querySelector('.pb-drop-line')).toBeNull()
    expect(editor.view.dom.querySelector('.pb-block-dragging')).toBeNull()
  })

  it('a drop moves the block, as one step of Undo', () => {
    const editor = editorWith('甲\n\n乙\n\n丙\n')
    startBlockDrag(editor, blockOf(editor, '丙'))
    editor.view.dom.dispatchEvent(dragEvent('dragover').event)
    const { event } = dragEvent('drop')
    editor.view.dom.dispatchEvent(event)
    expect(event.defaultPrevented).toBe(true)
    // (Without layout every gap is as near as the next; the first one is taken.)
    expect(markdownOf(editor)).toBe('丙\n\n甲\n\n乙\n')
    expect(editor.view.dom.querySelector('.pb-drop-line')).toBeNull()
    editor.commands.undo()
    expect(markdownOf(editor)).toBe('甲\n\n乙\n\n丙\n')
  })

  it('a list item is dropped between items only', () => {
    const editor = editorWith('段\n\n- a\n- b\n- c\n')
    startBlockDrag(editor, blockOf(editor, 'c'))
    editor.view.dom.dispatchEvent(dragEvent('dragover').event)
    editor.view.dom.dispatchEvent(dragEvent('drop').event)
    expect(markdownOf(editor)).toBe('段\n\n- c\n- a\n- b\n')
  })

  it('a block that is still there when a change came before it is moved', () => {
    const editor = editorWith('甲\n\n乙\n\n丙\n')
    startBlockDrag(editor, blockOf(editor, '丙'))
    editor.view.dom.dispatchEvent(dragEvent('dragover').event)
    // An upload lands above it, say.
    editor.commands.insertContentAt(editor.state.doc.child(0).nodeSize, {
      type: 'paragraph',
      content: [{ type: 'text', text: '新' }],
    })
    editor.view.dom.dispatchEvent(dragEvent('drop').event)
    expect(markdownOf(editor)).toBe('丙\n\n甲\n\n新\n\n乙\n')
  })

  it('a document replaced while dragging calls the drop off', () => {
    const editor = editorWith('甲\n\n乙\n\n丙\n')
    startBlockDrag(editor, blockOf(editor, '丙'))
    editor.view.dom.dispatchEvent(dragEvent('dragover').event)
    editor.commands.setContent(markdownToDoc('另一页\n\n也不同\n'))
    const { event } = dragEvent('drop')
    editor.view.dom.dispatchEvent(event)
    // Nothing moved, and what was dragged is not written into the page as text either.
    expect(event.defaultPrevented).toBe(true)
    expect(markdownOf(editor)).toBe('另一页\n\n也不同\n')
  })

  it('a drop of a block no longer being dragged is not written as text', () => {
    const editor = editorWith('甲\n')
    const { event } = dragEvent('drop')
    editor.view.dom.dispatchEvent(event)
    expect(event.defaultPrevented).toBe(true)
    expect(markdownOf(editor)).toBe('甲\n')
  })

  it('carries the block as it is dragged: the block at the position', () => {
    const editor = editorWith('甲\n\n乙\n')
    const block = blockOf(editor, '乙')
    expect(blockAt(editor.state.doc.resolve(block.pos + 1))!.node.textContent).toBe('乙')
  })
})
