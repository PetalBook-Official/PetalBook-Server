// The block handle's part in the editor: the keys (move the block with the cursor, open its menu), the drag of a
// block, and what is drawn in the document for it (the line where it will land, the block that is being dragged
// or has its menu open). The handle itself and the menu are BlockHandleLayer.tsx's.
//
// A drag starts at the grip (a native drag, from the layer) and is held here as a position in the document, which
// is mapped through every change: if the document is replaced or an upload lands while the block is being
// dragged, the position either still holds the same block (and the drop goes ahead) or the drop is cancelled.

import { Extension, type Editor } from '@tiptap/core'
import { Plugin, PluginKey, type EditorState, type Transaction } from '@tiptap/pm/state'
import { Decoration, DecorationSet, type EditorView } from '@tiptap/pm/view'
import { docToMarkdown, type DocJSON } from '@/markdown'
import { t } from '@/i18n'
import { deleteBlock, dropGaps, duplicateBlock, moveBlock, moveBlockTo, selectedBlock, type Block } from './blockOps'

interface State {
  drag: Block | null
  // Where the dragged block would land now: one of its `dropGaps`.
  gap: number | null
  // The block with the cursor is drawn as the one a menu is about to act on.
  outline: boolean
}
type Meta =
  | { type: 'start'; block: Block }
  | { type: 'gap'; gap: number | null }
  | { type: 'end' }
  | { type: 'outline'; on: boolean }

const key = new PluginKey<State>('blockHandle')
// Set on what a block drag carries, so a drop that is no longer ours is not taken for text.
export const BLOCK_MIME = 'application/x-petalbook-block'

export interface BlockHandleState {
  // The block menu is asked for with the keyboard (or from the bar above a phone's keyboard).
  menu: 'keyboard' | 'bar' | null
  // What a screen reader is told about what just happened.
  message: string
}

export interface BlockHandleStorage {
  state: BlockHandleState
  listeners: Set<() => void>
  set: (patch: Partial<BlockHandleState>) => void
}

export const blockHandleOf = (editor: Editor): BlockHandleStorage =>
  (editor.storage as unknown as { blockHandle: BlockHandleStorage }).blockHandle

let announced = 0
// Says something to a screen reader. (The same words again are told as new: the text differs by an invisible mark.)
export function announce(editor: Editor, text: string) {
  announced++
  blockHandleOf(editor).set({ message: announced % 2 ? text : `${text}\u200b` })
}

// What a block drag leaves of the block as text outside the page: its Markdown.
export function blockMarkdown(editor: Editor, block: Block): string {
  try {
    const parent = editor.state.doc.resolve(block.pos).parent
    const json = block.kind === 'item' ? { ...parent.toJSON(), content: [block.node.toJSON()] } : block.node.toJSON()
    return docToMarkdown({ type: 'doc', content: [json] } as DocJSON)
  } catch {
    return block.node.textContent
  }
}

const dispatchMeta = (view: EditorView, meta: Meta) => view.dispatch(view.state.tr.setMeta(key, meta))
export const startBlockDrag = (editor: Editor, block: Block) => dispatchMeta(editor.view, { type: 'start', block })
export const endBlockDrag = (editor: Editor) => {
  if (!editor.isDestroyed && key.getState(editor.state)?.drag) dispatchMeta(editor.view, { type: 'end' })
}
export const outlineBlock = (editor: Editor, on: boolean) => {
  if (!editor.isDestroyed && key.getState(editor.state)?.outline !== on)
    dispatchMeta(editor.view, { type: 'outline', on })
}

// --- what the menu and the keys do to a block ---

export type BlockAction = 'up' | 'down' | 'duplicate' | 'delete'
const DONE: Record<BlockAction, () => string> = {
  up: () => t.block.movedUp,
  down: () => t.block.movedDown,
  duplicate: () => t.block.duplicated,
  delete: () => t.block.deleted,
}

// Does the action to the block (as it is now: false when it has gone), in one change, and says so.
export function actOnBlock(editor: Editor, block: Block, action: BlockAction): boolean {
  if (!editor.isEditable) return false
  const tr = editor.state.tr
  const done =
    action === 'up'
      ? moveBlock(tr, block, -1)
      : action === 'down'
        ? moveBlock(tr, block, 1)
        : action === 'duplicate'
          ? duplicateBlock(tr, block)
          : deleteBlock(tr, block)
  if (!done) return false
  editor.view.dispatch(tr.scrollIntoView())
  editor.view.focus()
  announce(editor, DONE[action]())
  return true
}

// --- where a drop would land ---

// The gap nearest to the pointer: by the line between the blocks it separates, and, where several lists end at one
// line, by how near the pointer is to the list's left edge.
function gapAt(view: EditorView, block: Block, e: DragEvent): number | null {
  let best: number | null = null
  let bestDistance = Infinity
  for (const gap of dropGaps(view.state.doc, block)) {
    const $g = view.state.doc.resolve(gap)
    const before = $g.nodeBefore ? view.nodeDOM(gap - $g.nodeBefore.nodeSize) : null
    const after = $g.nodeAfter ? view.nodeDOM(gap) : null
    const a = before instanceof HTMLElement ? before.getBoundingClientRect() : null
    const b = after instanceof HTMLElement ? after.getBoundingClientRect() : null
    const y = a && b ? (a.bottom + b.top) / 2 : b ? b.top : a ? a.bottom : 0
    const x = (b ?? a)?.left ?? 0
    const distance = Math.abs(e.clientY - y) + Math.abs(e.clientX - x) * 0.05
    if (distance < bestDistance) {
      best = gap
      bestDistance = distance
    }
  }
  return best
}

const indicator = (kind: Block['kind']) => () => {
  const dom = document.createElement(kind === 'item' ? 'li' : 'div')
  dom.className = 'pb-drop-line'
  dom.setAttribute('aria-hidden', 'true')
  return dom
}

const decorationsOf = (state: EditorState): DecorationSet | null => {
  const s = key.getState(state)
  if (!s) return null
  const list: Decoration[] = []
  if (s.drag) {
    list.push(Decoration.node(s.drag.pos, s.drag.pos + s.drag.node.nodeSize, { class: 'pb-block-dragging' }))
    if (s.gap !== null) list.push(Decoration.widget(s.gap, indicator(s.drag.kind), { key: `drop-${s.gap}`, side: -1 }))
  }
  if (s.outline) {
    const block = selectedBlock(state)
    if (block) list.push(Decoration.node(block.pos, block.pos + block.node.nodeSize, { class: 'pb-block-active' }))
  }
  return list.length ? DecorationSet.create(state.doc, list) : null
}

const applyState = (tr: Transaction, value: State): State => {
  const meta = tr.getMeta(key) as Meta | undefined
  let next = value
  if (meta?.type === 'start') next = { ...value, drag: meta.block, gap: null }
  else if (meta?.type === 'gap') next = { ...value, gap: meta.gap }
  else if (meta?.type === 'end') next = { ...value, drag: null, gap: null }
  else if (meta?.type === 'outline') next = { ...value, outline: meta.on }
  // A change while dragging: the block is where it is now, or the drag is off.
  if (next.drag && tr.docChanged && meta?.type !== 'start') {
    const mapped = tr.mapping.mapResult(next.drag.pos, 1)
    const node = mapped.deleted ? null : tr.doc.nodeAt(mapped.pos)
    next =
      node && node.eq(next.drag.node)
        ? {
            ...next,
            drag: { ...next.drag, pos: mapped.pos, node },
            gap: next.gap === null ? null : tr.mapping.map(next.gap, -1),
          }
        : { ...next, drag: null, gap: null }
  }
  return next
}

export const BlockHandle = Extension.create<Record<string, never>, BlockHandleStorage>({
  name: 'blockHandle',
  // Before the drop cursor and the file drop, which take the same events.
  priority: 1000,

  addStorage() {
    return {
      state: { menu: null, message: '' },
      listeners: new Set(),
      set(this: BlockHandleStorage, patch: Partial<BlockHandleState>) {
        this.state = { ...this.state, ...patch }
        this.listeners.forEach((l) => l())
      },
    } satisfies BlockHandleStorage
  },

  addKeyboardShortcuts() {
    const move = (dir: -1 | 1) => () => {
      const { editor } = this
      if (!editor.isEditable) return false
      const block = selectedBlock(editor.state)
      if (!block) return false
      // At the end of its list or page the key does nothing, and is not the browser's selecting either.
      actOnBlock(editor, block, dir < 0 ? 'up' : 'down')
      return true
    }
    return {
      'Mod-Shift-ArrowUp': move(-1),
      'Mod-Shift-ArrowDown': move(1),
      'Mod-/': () => {
        const { editor } = this
        if (!editor.isEditable || !selectedBlock(editor.state)) return false
        blockHandleOf(editor).set({ menu: 'keyboard' })
        return true
      },
    }
  },

  addProseMirrorPlugins() {
    return [
      new Plugin<State>({
        key,
        state: {
          init: () => ({ drag: null, gap: null, outline: false }),
          apply: applyState,
        },
        props: {
          decorations: decorationsOf,
          handleDOMEvents: {
            dragenter: (view, e) => {
              if (!key.getState(view.state)?.drag) return false
              e.preventDefault()
              return true
            },
            dragover: (view, e) => {
              const s = key.getState(view.state)
              if (!s?.drag) return false
              // Dropping is allowed where the line is drawn; no other drop cursor is: the drop cursor listens to the
              // editor's element itself, after this, so the event stops here.
              e.preventDefault()
              e.stopImmediatePropagation()
              if (e.dataTransfer) e.dataTransfer.dropEffect = 'move'
              const gap = gapAt(view, s.drag, e)
              if (gap !== s.gap) dispatchMeta(view, { type: 'gap', gap })
              return true
            },
            dragleave: (view, e) => {
              const s = key.getState(view.state)
              if (s?.drag && s.gap !== null && !view.dom.contains(e.relatedTarget as Node | null))
                dispatchMeta(view, { type: 'gap', gap: null })
              return false
            },
            drop: (view, e) => {
              const s = key.getState(view.state)
              if (!s?.drag) {
                // A block that is no longer being dragged (the drag was called off) is not text to be written.
                if (e.dataTransfer?.types.includes(BLOCK_MIME)) {
                  e.preventDefault()
                  return true
                }
                return false
              }
              e.preventDefault()
              const gap = s.gap ?? gapAt(view, s.drag, e)
              const tr = view.state.tr
              const moved = gap !== null && moveBlockTo(tr, s.drag, gap)
              view.dispatch(tr.setMeta(key, { type: 'end' } satisfies Meta).scrollIntoView())
              if (moved) announce(this.editor, t.block.moved)
              return true
            },
          },
        },
        view: (view) => {
          // The drag ended somewhere else (outside the page, or Esc): the state is not left holding it.
          const end = () => {
            if (!view.isDestroyed && key.getState(view.state)?.drag) dispatchMeta(view, { type: 'end' })
          }
          window.addEventListener('dragend', end)
          return { destroy: () => window.removeEventListener('dragend', end) }
        },
      }),
    ]
  },
})
