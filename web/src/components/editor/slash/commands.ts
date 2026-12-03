// What the `/` menu offers. Each item wraps a command the toolbar has (or had) as a button, so what a
// choice does is what that button does; the menu only adds finding it by typing.
//
// The keyword lists are written by hand (pinyin and its initials, the English word, the Markdown token):
// a pinyin library would cost more than these twenty lines of words are worth.

import type { ChainedCommands, Editor } from '@tiptap/core'
import type { Node as PMNode } from '@tiptap/pm/model'
import { Selection, type Transaction } from '@tiptap/pm/state'
import { en } from '@/i18n/en'
import { zhCN } from '@/i18n/zh-CN'
import { t } from '@/i18n'
import { closeGroup } from '../closeGroup'
import { canInsertFootnote, insertFootnote } from '../footnote'
import { isList } from '../block/blockOps'
import { insertTable, inTableCell } from '../table/tableOps'

export type CommandId = keyof typeof zhCN.slash.items
export interface Range {
  from: number
  to: number
}

// What the menu can reach that the editor itself does not know of: the pickers for files, and whether the page
// has the `[[` picker.
export interface Features {
  files: boolean
  links: boolean
}
export interface Env {
  // `original`: the pictures are uploaded as they are, not compressed.
  pickImage?: (original: boolean) => void
  pickFile?: () => void
}

export interface SlashCommand {
  id: CommandId
  group: 'turn' | 'insert'
  keywords: string[]
  // A block cannot be made in a table cell (a cell is one line of text in Markdown); an inline item can.
  inline: boolean
  feature?: keyof Features
  // The command as a chain, when it is one: `can()` is asked of it, and it is what runs.
  chain?: (c: ChainedCommands) => ChainedCommands
  // Anything else the item needs for itself.
  allowed?: (editor: Editor) => boolean
  run?: (editor: Editor, range: Range, env: Env) => boolean
}

// A line of text that takes inline content: where a reference, a link or a date can be written.
const inText = (editor: Editor) => {
  const { $to } = editor.state.selection
  return $to.parent.inlineContent && !$to.parent.type.spec.code
}

export const localDate = (d = new Date()): string =>
  `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`

const heading = (level: 1 | 2 | 3 | 4) => (c: ChainedCommands) => c.setHeading({ level })
const hKeys = (n: number, word: string) => [
  'biaoti',
  'bt',
  `h${n}`,
  `heading ${n}`,
  'heading',
  'title',
  '#'.repeat(n),
  word,
]

function pickImage(editor: Editor, range: Range, env: Env, original: boolean): boolean {
  if (!env.pickImage) return false
  editor.chain().focus().command(closeGroup).deleteRange(range).run()
  env.pickImage(original)
  return true
}

export const COMMANDS: SlashCommand[] = [
  {
    id: 'text',
    group: 'turn',
    inline: false,
    keywords: ['zhengwen', 'zw', 'text', 'paragraph', 'p'],
    chain: (c) => c.setParagraph(),
  },
  { id: 'h1', group: 'turn', inline: false, keywords: hKeys(1, 'dabiaoti'), chain: heading(1) },
  { id: 'h2', group: 'turn', inline: false, keywords: hKeys(2, 'erji'), chain: heading(2) },
  { id: 'h3', group: 'turn', inline: false, keywords: hKeys(3, 'sanji'), chain: heading(3) },
  { id: 'h4', group: 'turn', inline: false, keywords: hKeys(4, 'siji'), chain: heading(4) },
  {
    id: 'bullet',
    group: 'turn',
    inline: false,
    keywords: ['wuxu', 'liebiao', 'wxlb', 'lb', 'bullet', 'list', 'ul', '-', '*'],
    chain: (c) => c.toggleBulletList(),
  },
  {
    id: 'ordered',
    group: 'turn',
    inline: false,
    keywords: ['youxu', 'liebiao', 'yxlb', 'lb', 'numbered', 'ordered', 'list', 'ol', '1.'],
    chain: (c) => c.toggleOrderedList(),
  },
  {
    id: 'task',
    group: 'turn',
    inline: false,
    keywords: ['daiban', 'db', 'renwu', 'rw', 'todo', 'task', 'checklist', 'checkbox', '[]'],
    chain: (c) => c.toggleTaskList(),
  },
  {
    id: 'quote',
    group: 'turn',
    inline: false,
    keywords: ['yinyong', 'yy', 'quote', 'blockquote', '>'],
    chain: (c) => c.toggleBlockquote(),
  },
  {
    id: 'code',
    group: 'turn',
    inline: false,
    keywords: ['daimakuai', 'dmk', 'daima', 'dm', 'code', 'codeblock', '```'],
    chain: (c) => c.toggleCodeBlock(),
  },
  {
    id: 'table',
    group: 'insert',
    inline: false,
    keywords: ['biaoge', 'bg', 'table', 'grid', '|'],
    run: (editor, range) => insertTable(editor, 3, 2, range),
    allowed: (editor) => editor.can().insertTable({ rows: 2, cols: 3, withHeaderRow: true }),
  },
  {
    id: 'rule',
    group: 'insert',
    inline: false,
    keywords: ['fengexian', 'fgx', 'fg', 'divider', 'rule', 'hr', 'line', '---'],
    chain: (c) => c.setHorizontalRule(),
  },
  {
    id: 'image',
    group: 'insert',
    inline: true,
    feature: 'files',
    keywords: ['tupian', 'tp', 'image', 'picture', 'pic', 'photo', 'img'],
    allowed: inText,
    run: (editor, range, env) => pickImage(editor, range, env, false),
  },
  {
    id: 'imageOriginal',
    group: 'insert',
    inline: true,
    feature: 'files',
    keywords: ['yuantu', 'yt', 'tupian', 'original', 'uncompressed', 'full size', 'image', 'picture', 'photo'],
    allowed: inText,
    run: (editor, range, env) => pickImage(editor, range, env, true),
  },
  {
    id: 'file',
    group: 'insert',
    inline: true,
    feature: 'files',
    keywords: ['fujian', 'fj', 'wenjian', 'wj', 'file', 'attach', 'attachment', 'upload'],
    allowed: inText,
    run: (editor, range, env) => {
      if (!env.pickFile) return false
      editor.chain().focus().command(closeGroup).deleteRange(range).run()
      env.pickFile()
      return true
    },
  },
  {
    id: 'page',
    group: 'insert',
    inline: true,
    feature: 'links',
    keywords: ['lianjie', 'lj', 'ljym', 'yemian', 'ym', 'page', 'link', 'wiki', '[['],
    allowed: inText,
    // The picker opens by itself on the brackets.
    run: (editor, range) => editor.chain().focus().command(closeGroup).deleteRange(range).insertContent('[[').run(),
  },
  {
    id: 'footnote',
    group: 'insert',
    inline: true,
    keywords: ['jiaozhu', 'jz', 'footnote', 'note', 'fn', '[^'],
    allowed: (editor) => canInsertFootnote(editor.state),
    run: (editor, range) => insertFootnote(editor, range),
  },
  {
    id: 'date',
    group: 'insert',
    inline: true,
    keywords: ['jintian', 'jt', 'riqi', 'rq', 'date', 'today', 'now'],
    allowed: inText,
    run: (editor, range) =>
      editor.chain().focus().command(closeGroup).deleteRange(range).insertContent(localDate()).run(),
  },
]

export const labelOf = (c: SlashCommand): string => t.slash.items[c.id]

// Whether the line with the cursor already is what the item makes: a heading of that level, or a line in a list of
// that kind (the nearest list around it) or in a quote. The item would do nothing there, or undo what it is.
function alreadyIs(editor: Editor, c: SlashCommand): boolean {
  const { $from } = editor.state.selection
  const line = $from.parent
  let list: PMNode | null = null
  let quote = false
  for (let d = $from.depth - 1; d > 0; d--) {
    const node = $from.node(d)
    if (!list && isList(node)) list = node
    if (node.type.name === 'blockquote') quote = true
  }
  switch (c.id) {
    case 'text':
      return line.type.name === 'paragraph'
    case 'h1':
    case 'h2':
    case 'h3':
    case 'h4':
      return line.type.name === 'heading' && line.attrs.level === Number(c.id.slice(1))
    case 'bullet':
      return list?.type.name === 'bulletList'
    case 'ordered':
      return list?.type.name === 'orderedList'
    case 'task':
      return list?.type.name === 'taskList'
    case 'quote':
      return quote
    case 'code':
      return line.type.name === 'codeBlock'
    default:
      return false
  }
}

// Whether the item can be done where the cursor is: asked of the editor itself, so a heading in a list item
// (not allowed there) is not offered, and in a table cell only what is inline. What the line already is is not
// offered either.
export function isAvailable(editor: Editor, c: SlashCommand, features: Features): boolean {
  if (c.feature && !features[c.feature]) return false
  return canRun(editor, c)
}

function canRun(editor: Editor, c: SlashCommand): boolean {
  if (inTableCell(editor.state) && !c.inline) return false
  if (alreadyIs(editor, c)) return false
  if (c.allowed && !c.allowed(editor)) return false
  if (c.chain && !c.chain(editor.can().chain()).run()) return false
  return true
}

export const availableCommands = (editor: Editor, features: Features = { files: true, links: true }) =>
  COMMANDS.filter((c) => isAvailable(editor, c, features))

// Runs the item in place of the typed `/query`. One chain, so one step of Undo. An item that cannot be done there
// does nothing at all: the typed text is not taken away for a command that then fails.
export function runCommand(editor: Editor, c: SlashCommand, range: Range, env: Env = {}): boolean {
  if (!canRun(editor, c)) return false
  if (c.run) return c.run(editor, range, env)
  return c.chain!(editor.chain().focus().command(closeGroup).deleteRange(range)).run()
}

// --- turning a block into something else, from the block menu (no typed text to replace) ---

// Whether the block already is what the item makes of it: it is then not offered (a toggle would undo it).
export function isCurrent(c: SlashCommand, node: PMNode, parent: PMNode | null): boolean {
  const here = parent && isList(parent) ? parent : node
  switch (c.id) {
    case 'h1':
    case 'h2':
    case 'h3':
    case 'h4':
      return here.type.name === 'heading' && here.attrs.level === Number(c.id.slice(1))
    case 'bullet':
      return here.type.name === 'bulletList'
    case 'ordered':
      return here.type.name === 'orderedList'
    case 'task':
      return here.type.name === 'taskList'
    case 'quote':
      return here.type.name === 'blockquote'
    case 'code':
      return here.type.name === 'codeBlock'
    default:
      return false
  }
}

// The cursor goes to the start of the block, so the commands act on it.
const inside =
  (pos: number) =>
  ({ tr }: { tr: Transaction }) => {
    tr.setSelection(Selection.near(tr.doc.resolve(pos + 1), 1))
    return true
  }

// Whether the item can turn the block (at `pos`) into what it is.
export const canTurnInto = (editor: Editor, c: SlashCommand, pos: number): boolean =>
  !!c.chain && c.chain(editor.can().chain().command(inside(pos))).run()

// Turns the block at `pos` into what the item is, as one step of Undo.
export const turnInto = (editor: Editor, c: SlashCommand, pos: number): boolean =>
  !!c.chain && c.chain(editor.chain().focus().command(closeGroup).command(inside(pos))).run()

// What is searched for an item: its label in both languages and its keywords, lower-cased.
const fields = new Map<CommandId, string[]>(
  COMMANDS.map((c) => [
    c.id,
    [zhCN.slash.items[c.id], en.slash.items[c.id], ...c.keywords].map((s) => s.toLowerCase()),
  ]),
)

// The items that match what was typed after the slash. Those with a word that starts with it come first, then
// those that have it inside; each keeps the order of the menu.
export function matchCommands(query: string, list: readonly SlashCommand[] = COMMANDS): SlashCommand[] {
  const q = query.trim().toLowerCase()
  if (!q) return [...list]
  const ranked: { c: SlashCommand; rank: number }[] = []
  for (const c of list) {
    const f = fields.get(c.id)!
    const rank = f.some((s) => s.startsWith(q)) ? 0 : f.some((s) => s.includes(q)) ? 1 : -1
    if (rank >= 0) ranked.push({ c, rank })
  }
  return ranked.sort((a, b) => a.rank - b.rank).map((r) => r.c)
}
