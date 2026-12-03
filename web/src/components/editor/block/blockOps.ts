// Moving, copying and removing the blocks of a page: what the handle beside a block and its menu do, and the
// keys. These are functions of a transaction, so each is one change (one step of Undo) and one save.
//
// Which blocks there are: the children of the document and every item of a list at any depth. Inside a quote or
// a table the whole quote or table is the block, and a footnote's definition has none (it belongs to its reference:
// removing it would leave `[^1]` pointing at nothing).

import { Fragment, type Node as PMNode, type ResolvedPos, type Schema } from '@tiptap/pm/model'
import { Selection, NodeSelection, TextSelection, type EditorState, type Transaction } from '@tiptap/pm/state'
import { canJoin } from '@tiptap/pm/transform'
import { closeHistory } from '@tiptap/pm/history'

export interface Block {
  // The position before the node.
  pos: number
  node: PMNode
  // A child of the document, or an item of a list.
  kind: 'top' | 'item'
}

const LISTS = new Set(['bulletList', 'orderedList', 'taskList'])
const ITEMS = new Set(['listItem', 'taskItem'])
// What is inside of these has no block of its own.
const FENCES = new Set(['blockquote', 'table', 'footnoteDef'])

export const isList = (node: PMNode | null | undefined): boolean => !!node && LISTS.has(node.type.name)
const isItem = (node: PMNode) => ITEMS.has(node.type.name)

const topBlock = (node: PMNode, pos: number): Block | null =>
  node.type.name === 'footnoteDef' ? null : { pos, node, kind: 'top' }

// The block that holds a position: the innermost list item, or else the child of the document.
export function blockAt($pos: ResolvedPos): Block | null {
  // Between two children of the document there is no node around the position: the one after it.
  if ($pos.depth === 0) return $pos.nodeAfter ? topBlock($pos.nodeAfter, $pos.pos) : null
  let fence = $pos.depth + 1
  for (let d = 1; d <= $pos.depth; d++) {
    if (FENCES.has($pos.node(d).type.name)) {
      fence = d
      break
    }
  }
  for (let d = Math.min($pos.depth, fence - 1); d >= 1; d--) {
    const node = $pos.node(d)
    if (isItem(node)) return { pos: $pos.before(d), node, kind: 'item' }
  }
  return topBlock($pos.node(1), $pos.before(1))
}

// The block of the selection (the cursor's, or the one selected).
export function selectedBlock(state: EditorState): Block | null {
  const sel = state.selection
  if (sel instanceof NodeSelection && sel.$from.depth === 0) return topBlock(sel.node, sel.from)
  return blockAt(sel.$head)
}

// The same block now: what is at its place, if that is what it was (a change since may have moved or replaced it).
export function stillThere(doc: PMNode, block: Block): Block | null {
  if (block.pos < 0 || block.pos >= doc.content.size) return null
  const node = doc.nodeAt(block.pos)
  return node && node.eq(block.node) ? { ...block, node } : null
}

// --- moving by one place ---

// The block it would swap with, if it can move that way: never out of its list (Shift-Tab does that) and not past
// the footnotes at the end.
function neighbour(doc: PMNode, block: Block, dir: -1 | 1): { node: PMNode; pos: number } | null {
  const $b = doc.resolve(block.pos)
  const i = $b.index() + dir
  if (i < 0 || i >= $b.parent.childCount) return null
  const node = $b.parent.child(i)
  if (block.kind === 'top' && node.type.name === 'footnoteDef') return null
  return { node, pos: dir < 0 ? block.pos - node.nodeSize : block.pos + block.node.nodeSize }
}

export const canMove = (doc: PMNode, block: Block, dir: -1 | 1): boolean => neighbour(doc, block, dir) !== null

// Two lists of one kind that end up side by side after a move are one list again: otherwise the page would be
// written with a second list in other markers. The first list's numbering stays.
function joinLists(tr: Transaction, seams: number[]) {
  for (const p of [...new Set(seams)].sort((a, b) => b - a)) {
    if (p <= 0 || p >= tr.doc.content.size) continue
    const $p = tr.doc.resolve(p)
    const a = $p.nodeBefore
    const b = $p.nodeAfter
    if (a && b && a.type === b.type && isList(a) && canJoin(tr.doc, p)) tr.join(p)
  }
}

// Where the selection goes when a block has moved: the cursor stays at the same place in it; a selection that was
// elsewhere goes into the block, so that the keys go on with it.
function settleSelection(tr: Transaction, before: Selection, block: Block, newStart: number, since: number) {
  const end = block.pos + block.node.nodeSize
  const maps = tr.mapping.slice(since)
  const delta = newStart - block.pos
  let next: Selection
  if (before instanceof NodeSelection && before.from === block.pos) {
    next = NodeSelection.create(tr.doc, maps.map(newStart))
  } else if (before instanceof TextSelection && before.from > block.pos && before.to < end) {
    next = TextSelection.create(tr.doc, maps.map(before.anchor + delta), maps.map(before.head + delta))
  } else {
    next = Selection.near(tr.doc.resolve(maps.map(newStart + 1)), 1)
  }
  tr.setSelection(next)
}

// Swaps the block with the one before or after it (in the same parent). False when there is none.
export function moveBlock(tr: Transaction, block: Block, dir: -1 | 1): boolean {
  const there = stillThere(tr.doc, block)
  const other = there && neighbour(tr.doc, there, dir)
  if (!there || !other) return false
  const before = tr.selection
  const first = dir < 0 ? there.node : other.node
  const second = dir < 0 ? other.node : there.node
  const from = Math.min(there.pos, other.pos)
  const to = from + there.node.nodeSize + other.node.nodeSize
  closeHistory(tr)
  tr.replaceWith(from, to, Fragment.from([first, second]))
  const newStart = dir < 0 ? from : from + other.node.nodeSize
  const since = tr.steps.length
  if (there.kind === 'top') joinLists(tr, [from, to])
  settleSelection(tr, before, there, newStart, since)
  return true
}

// --- moving anywhere ---

// The places a block can be dropped at: the gaps between the children of the document, or the gaps between the
// items of any list, by what it is. Not where it already is, not inside itself.
export function dropGaps(doc: PMNode, block: Block): number[] {
  const end = block.pos + block.node.nodeSize
  const gaps: number[] = []
  const add = (pos: number) => {
    if (pos !== block.pos && pos !== end) gaps.push(pos)
  }
  if (block.kind === 'top') {
    let pos = 0
    doc.forEach((child) => {
      // Footnotes stay at the end of the page.
      if (child.type.name === 'footnoteDef') return
      add(pos)
      pos += child.nodeSize
    })
    add(pos)
    return gaps
  }
  doc.descendants((node, pos) => {
    if (FENCES.has(node.type.name) || (node === block.node && pos === block.pos)) return false
    if (!isList(node)) return true
    node.forEach((_, offset, index) => {
      if (node.canReplaceWith(index, index, block.node.type)) add(pos + 1 + offset)
    })
    if (node.canReplaceWith(node.childCount, node.childCount, block.node.type)) add(pos + 1 + node.content.size)
    return true
  })
  return gaps
}

// Moves the block to a gap of `dropGaps`. False when it is not one, or the block is not what it was.
export function moveBlockTo(tr: Transaction, block: Block, gap: number): boolean {
  const there = stillThere(tr.doc, block)
  if (!there || !dropGaps(tr.doc, there).includes(gap)) return false
  const size = there.node.nodeSize
  const before = tr.selection
  closeHistory(tr)
  const target = gap > there.pos ? gap - size : gap
  tr.delete(there.pos, there.pos + size)
  tr.insert(target, there.node)
  // Where it came from is now a seam, and so are both of its new sides.
  const seam = there.pos >= target ? there.pos + size : there.pos
  const since = tr.steps.length
  if (there.kind === 'top') joinLists(tr, [seam, target, target + size])
  settleSelection(tr, before, there, target, since)
  return true
}

// --- copying and removing ---

// A copy right after the block, with the cursor in it.
export function duplicateBlock(tr: Transaction, block: Block): boolean {
  const there = stillThere(tr.doc, block)
  if (!there) return false
  const before = tr.selection
  const end = there.pos + there.node.nodeSize
  closeHistory(tr)
  tr.insert(end, there.node)
  settleSelection(tr, before, there, end, tr.steps.length)
  return true
}

// The children of the document that are text, lists and the like: not the footnotes at its end.
const bodyCount = (doc: PMNode) => {
  let n = 0
  doc.forEach((child) => {
    if (child.type.name !== 'footnoteDef') n++
  })
  return n
}

// Takes the block away. What is left stays well formed: a list that loses its last item goes, and a page that loses
// its last block keeps an empty paragraph.
export function deleteBlock(tr: Transaction, block: Block, schema: Schema = tr.doc.type.schema): boolean {
  const there = stillThere(tr.doc, block)
  if (!there) return false
  let from = there.pos
  let to = from + there.node.nodeSize
  const $b = tr.doc.resolve(from)
  if (there.kind === 'item' && $b.parent.childCount === 1) {
    from = $b.before()
    to = $b.after()
  }
  closeHistory(tr)
  if (tr.doc.resolve(from).depth === 0 && bodyCount(tr.doc) <= 1) {
    tr.replaceWith(from, to, schema.nodes.paragraph.create())
    tr.setSelection(TextSelection.create(tr.doc, from + 1))
  } else {
    tr.delete(from, to)
    tr.setSelection(Selection.near(tr.doc.resolve(Math.min(from, tr.doc.content.size)), 1))
  }
  return true
}

// An empty block after this one, to write in: a paragraph, or in a list an empty item. `text` is what it starts
// with. The cursor goes after it.
export function addBlockAfter(tr: Transaction, block: Block, text: string): boolean {
  const there = stillThere(tr.doc, block)
  if (!there) return false
  const { schema } = tr.doc.type
  const end = there.pos + there.node.nodeSize
  const paragraph = schema.nodes.paragraph.create(null, text ? schema.text(text) : undefined)
  const node = there.kind === 'item' ? there.node.type.create(null, paragraph) : paragraph
  closeHistory(tr)
  tr.insert(end, node)
  tr.setSelection(TextSelection.create(tr.doc, end + (there.kind === 'item' ? 2 : 1) + text.length))
  return true
}
