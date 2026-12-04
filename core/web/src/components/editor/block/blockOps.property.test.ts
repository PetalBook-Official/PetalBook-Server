// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import type { Node as PMNode } from '@tiptap/pm/model'
import type { Transaction } from '@tiptap/pm/state'
import { docToMarkdown, markdownToDoc, type DocJSON } from '@/markdown'
import { destroyEditors } from '@/testing/editors'
import { markdownOf, pageEditor } from '../pageTestKit'
import { canMove, deleteBlock, dropGaps, duplicateBlock, isList, moveBlock, moveBlockTo, type Block } from './blockOps'

// Every block operation, on every block with a handle, at every place it can go, over pages with lists of every
// kind: what is left is a page that can be saved and opened again as it was, and nothing but the block moved.

afterEach(destroyEditors)

const FIXTURES = [
  '- a\n  - b\n- c\n',
  '- [ ] a\n\n段落\n\n- [x] b\n',
  '1. a\n\n段落\n\n3. b\n',
  '- a\n  1. a1\n  2. a2\n- b\n  - [ ] b1\n\n段\n\n5. c\n6. d\n   - d1\n',
  '- [ ] t1\n- [x] t2\n  - [ ] t21\n\n尾\n',
  '7. x\n8. y\n\n- z\n',
  '- a\n\n<!-- -->\n\n- b\n',
  '3. a\n\n<!-- -->\n\n1. b\n2. c\n',
  '- x\n\n段\n\n- y\n\n尾\n',
  '# 标题\n\n> - 引\n\n- a\n- b\n\n正文[^1]\n\n[^1]: 注\n',
]

const ITEMS = new Set(['listItem', 'taskItem'])
const FENCES = new Set(['blockquote', 'table', 'footnoteDef'])

// Every block that has a handle, in document order.
function blocks(doc: PMNode): Block[] {
  const out: Block[] = []
  doc.forEach((child, pos) => {
    if (child.type.name !== 'footnoteDef') out.push({ pos, node: child, kind: 'top' })
  })
  doc.descendants((node, pos) => {
    if (FENCES.has(node.type.name)) return false
    if (ITEMS.has(node.type.name)) out.push({ pos, node, kind: 'item' })
    return true
  })
  return out
}

const md = (nodes: readonly PMNode[]) =>
  docToMarkdown({ type: 'doc', content: nodes.map((n) => n.toJSON()) } as DocJSON)

// What each block says on its own: a block outside a list by its Markdown, an item by its kind, its box and what is
// in it apart from its own sublists, and a list by its kind and its first number.
function signatures(node: PMNode, out: string[] = []): string[] {
  const walk = (n: PMNode) => {
    if (isList(n)) {
      out.push(`list ${n.type.name} ${n.attrs.start ?? ''}`)
      n.forEach(walk)
    } else if (ITEMS.has(n.type.name)) {
      const own: PMNode[] = []
      n.forEach((c) => (isList(c) ? walk(c) : own.push(c)))
      out.push(`item ${n.type.name} ${n.attrs.checked ?? ''} ${md(own)}`)
    } else if (n.type.name !== 'doc') out.push(`block ${md([n])}`)
    else n.forEach(walk)
  }
  walk(node)
  return out
}
const sorted = (a: string[]) => [...a].sort()
const without = (all: string[], gone: string[]) => {
  const rest = [...all]
  for (const g of gone) {
    const i = rest.indexOf(g)
    if (i >= 0) rest.splice(i, 1)
  }
  return rest
}
// Lists are counted apart: a list that loses its only item goes.
const lists = (s: string[]) => s.filter((x) => x.startsWith('list '))
const rest = (s: string[]) => s.filter((x) => !x.startsWith('list '))

function empties(doc: PMNode): number {
  let n = 0
  doc.descendants((node) => {
    if (node.type.name === 'paragraph' && node.content.size === 0) n++
    if (ITEMS.has(node.type.name) && node.textContent === '' && node.childCount <= 1) n++
  })
  return n
}

function contains(doc: PMNode, node: PMNode): boolean {
  let found = false
  doc.descendants((n) => {
    if (!found && n.eq(node)) found = true
    return !found
  })
  return found
}

type Op = 'move' | 'duplicate' | 'delete'

// (Each run on a page of its own: a block is found again by its place in the list of blocks.)
function check(source: string, index: number, op: Op, run: (tr: Transaction, block: Block) => boolean, what: string) {
  const editor = pageEditor(source)
  const before = editor.state.doc
  const block = blocks(before)[index]
  const tr = editor.state.tr
  expect(run(tr, block), what).toBe(true)
  editor.view.dispatch(tr)
  const after = editor.state.doc
  // Well formed.
  expect(() => after.check(), what).not.toThrow()
  // Nothing empty that was not there (a page that loses its last block keeps one empty paragraph).
  const emptied = op === 'delete' && before.childCount - (after.childCount - 1) >= 1 && after.textContent === ''
  expect(empties(after), what).toBeLessThanOrEqual(empties(before) + (emptied ? 1 : 0))
  // The block itself, where it is now, is what it was.
  if (op !== 'delete') expect(contains(after, block.node), what).toBe(true)
  // Every other block is what it was.
  const was = signatures(before)
  const mine = signatures(block.node)
  const now = signatures(after)
  const expected = op === 'move' ? was : op === 'duplicate' ? [...was, ...mine] : without(was, mine)
  expect(
    sorted(rest(now)).filter((x) => !(emptied && x === 'block ')),
    what,
  ).toEqual(sorted(rest(expected)))
  // And in the order they were: a move takes one block out and puts it in, and does not shuffle the others.
  if (op === 'move') {
    const kept = (all: string[]) => without(rest(all), rest(mine))
    const gone = without(lists(was), lists(now))
    expect(kept(now), what).toEqual(without(kept(was), gone))
  }
  // No list appears, and none changes its kind or its first number; one may go with its only item.
  const listsNow = lists(now)
  expect(without(listsNow, lists(expected)), what).toEqual([])
  expect(listsNow.length, what).toBeGreaterThanOrEqual(lists(expected).length - 1)
  // Saved, the page reads back as it is, and saving it again gives the same file.
  const saved = markdownOf(editor)
  expect(docToMarkdown(markdownToDoc(saved)), what).toBe(saved)
  const reread = pageEditor(saved).state.doc
  expect(sorted(signatures(reread)), what).toEqual(sorted(now))
}

describe('block operations on every block, at every place', () => {
  for (const fixture of FIXTURES) {
    // As the page is saved: the fixture once through the editor.
    const source = docToMarkdown(markdownToDoc(fixture))
    const label = JSON.stringify(fixture)

    it(`moving anywhere: ${label}`, () => {
      const doc = pageEditor(source).state.doc
      blocks(doc).forEach((block, i) => {
        for (const gap of dropGaps(doc, block)) {
          const what = `${label}: ${JSON.stringify(block.node.textContent)} to ${gap}`
          check(source, i, 'move', (tr, b) => moveBlockTo(tr, b, gap), what)
        }
      })
    })

    it(`moving up and down, copying and removing: ${label}`, () => {
      const doc = pageEditor(source).state.doc
      blocks(doc).forEach((block, i) => {
        const what = (op: string) => `${label}: ${op} ${JSON.stringify(block.node.textContent)}`
        for (const dir of [-1, 1] as const)
          if (canMove(doc, block, dir)) check(source, i, 'move', (tr, b) => moveBlock(tr, b, dir), what(`${dir}`))
        check(source, i, 'duplicate', (tr, b) => duplicateBlock(tr, b), what('duplicate'))
        check(source, i, 'delete', (tr, b) => deleteBlock(tr, b), what('delete'))
      })
    })
  }
})
