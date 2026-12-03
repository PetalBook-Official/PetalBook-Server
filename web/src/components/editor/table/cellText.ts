// What is typed or pasted in a table cell stays text in the cell. The schema keeps anything but paragraphs out of
// a cell (see `CELL_CONTENT` in markdown/extensions.ts), so the rules for a list, a quote or a heading simply do not
// apply there. Two things would still lose text: a typed `---`, whose rule deletes the dashes and then has nowhere
// to put the rule, and a paste of blocks, which ProseMirror would drop for want of a place. Here the dashes stay
// typed, and pasted blocks become their text.

import { Extension, InputRule } from '@tiptap/core'
import { Fragment, Slice, type Node as PMNode, type ResolvedPos, type Schema } from '@tiptap/pm/model'
import { Plugin, PluginKey } from '@tiptap/pm/state'

export function inTableCell($pos: ResolvedPos): boolean {
  for (let d = $pos.depth; d > 0; d--) {
    const role = $pos.node(d).type.spec.tableRole
    if (role === 'cell' || role === 'header_cell') return true
  }
  return false
}

// The same as the horizontal rule's own rule (`@tiptap/extension-horizontal-rule`).
const RULE = /^(?:---|—-|___\s|\*\*\*\s)$/

// The inline content of a text block, as a paragraph can hold it: a code block's lines are joined by line breaks.
function inlineOf(schema: Schema, block: PMNode): PMNode[] {
  if (!block.type.spec.code) {
    const out: PMNode[] = []
    block.forEach((n) => out.push(n))
    return out
  }
  const out: PMNode[] = []
  block.textContent.split('\n').forEach((line, i) => {
    if (i > 0) out.push(schema.nodes.hardBreak.create())
    if (line) out.push(schema.text(line))
  })
  return out
}

const isCellRole = (node: PMNode) => {
  const role = node.type.spec.tableRole
  return role === 'table' || role === 'row' || role === 'cell' || role === 'header_cell'
}

// A pasted slice as a cell can hold it: each text block it holds becomes a paragraph of its inline content. Cells
// and tables are left as they are (the table extension pastes them as cells).
export function flattenForCell(slice: Slice, schema: Schema): Slice {
  let blocks = false
  let cells = false
  slice.content.descendants((node) => {
    if (isCellRole(node)) cells = true
    if (node.isBlock && node.type !== schema.nodes.paragraph) blocks = true
    return !cells
  })
  if (cells || !blocks) return slice
  const paragraphs: PMNode[] = []
  slice.content.descendants((node) => {
    if (!node.isTextblock) return true
    const inline = inlineOf(schema, node)
    if (inline.length) paragraphs.push(schema.nodes.paragraph.create(null, inline))
    return false
  })
  if (!paragraphs.length) return Slice.empty
  // Open at both ends: the first line joins the text before the cursor, the last the text after it.
  return new Slice(Fragment.fromArray(paragraphs), 1, 1)
}

export const CellText = Extension.create({
  name: 'cellText',
  // Before the horizontal rule's rule, which would otherwise take `---` first.
  priority: 1000,

  addInputRules() {
    return [
      new InputRule({
        find: RULE,
        undoable: false,
        handler: ({ state, range, match }) => {
          if (!inTableCell(state.doc.resolve(range.from))) return null
          const { tr } = state
          // The rule runs on the text as it is once typed (Tiptap has put the typed character in already): it is
          // left as it is, by a change that changes nothing, so that no later rule takes it. Where it is not in yet,
          // it goes in as text.
          const there = tr.doc.textBetween(range.from, range.to)
          if (there === match[0]) tr.replace(range.from, range.to, tr.doc.slice(range.from, range.to))
          else tr.insertText(match[0].slice(there.length), tr.selection.from, tr.selection.to)
        },
      }),
    ]
  },

  addProseMirrorPlugins() {
    return [
      new Plugin({
        key: new PluginKey('cellText'),
        props: {
          transformPasted: (slice, view) =>
            inTableCell(view.state.selection.$from) ? flattenForCell(slice, view.state.schema) : slice,
        },
      }),
    ]
  },
})
