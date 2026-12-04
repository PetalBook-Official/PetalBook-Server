// Typing `/` in a page (at the start of a block or after a space; `、` at the start of a block, what a Chinese
// input method writes for the key) opens a menu of what to insert or what to turn the block into. This file finds
// the trigger and hands the keys to the menu; the list and what a choice does are SlashMenu.tsx's and commands.ts's.
//
// It follows the picker of `[[` (pageLinkPicker.ts), with one difference. An Android keyboard composes every word
// it types, so the letters after the slash arrive as composition text: once the menu is open that text still
// filters it. It does not open mid-composition (the text is not settled), and its keys and its choice wait
// for the composition to end, as the picker's.

import { Extension, type Editor } from '@tiptap/core'
import { Plugin, PluginKey } from '@tiptap/pm/state'
import type { EditorView } from '@tiptap/pm/view'

export interface SlashTrigger {
  // From the slash to the cursor: what a choice replaces.
  from: number
  to: number
  // What was typed after the slash.
  query: string
  // Typed, or opened by a `+` button: a menu that a `+` opened and that closes with nothing typed takes the
  // slash it wrote away again.
  origin: 'typed' | 'button'
}

export interface SlashStorage {
  trigger: SlashTrigger | null
  listeners: Set<() => void>
  // The menu's handler for a key while it is open; true when it used the key.
  onKey: ((e: KeyboardEvent) => boolean) | null
  setKeyHandler: (fn: ((e: KeyboardEvent) => boolean) | null) => void
  // Closes the menu until the slash is typed again (the typed text stays).
  dismiss: () => void
  // For a `+` button, before it writes the slash: the next menu that opens is the button's. `block` says an
  // empty block was inserted for the slash, which goes with it.
  arm: (block: boolean) => void
  // A choice is about to replace the typed text: the menu is not to tidy up after itself.
  settle: (on?: boolean) => void
  pending: { block: boolean } | null
}

const key = new PluginKey('slashMenu')
// A slash after a space (or at the start of the block) and up to 24 characters without a space.
const TRIGGER = /(?:^|\s)[/／]([^\s￼]{0,24})$/
// A 、 is also a Chinese comma: after it only letters and digits make a query (`、bt`), so that `、表` at the start
// of a line is text, and Enter there is a new line.
const TRIGGER_CJK = /^、([A-Za-z0-9]{0,24})$/

export const slashOf = (editor: Editor): SlashStorage =>
  (editor.storage as unknown as { slashMenu: SlashStorage }).slashMenu

export const SlashMenuTrigger = Extension.create<Record<string, never>, SlashStorage>({
  name: 'slashMenu',

  addStorage() {
    // (`this`, not a variable: the editor may hand out a copy of the storage.)
    return {
      trigger: null,
      listeners: new Set(),
      onKey: null,
      setKeyHandler(this: SlashStorage, fn: ((e: KeyboardEvent) => boolean) | null) {
        this.onKey = fn
      },
      dismiss: () => {},
      arm(this: SlashStorage, block: boolean) {
        this.pending = { block }
      },
      settle: () => {},
      pending: null,
    } satisfies SlashStorage
  },

  addProseMirrorPlugins() {
    const storage = this.storage
    const editor = this.editor
    // Where the slash was when the person pressed Esc: not offered again there.
    let dismissedAt = -1
    let block = false
    let settled = false

    // A menu a `+` button opened, closed with nothing typed: the slash it wrote (and the empty block it wrote it
    // in) go again. Later than the update that closed it: a view does not take transactions in its own update.
    const takeBack = (view: EditorView, was: SlashTrigger, withBlock: boolean) =>
      queueMicrotask(() => {
        if (view.isDestroyed || !view.editable) return
        const { state } = view
        if (was.from + 1 > state.doc.content.size) return
        if (state.doc.textBetween(was.from, was.from + 1, undefined, '￼') !== '/') return
        const tr = state.tr.delete(was.from, was.from + 1)
        const $p = tr.doc.resolve(was.from)
        if (withBlock && $p.parent.type.name === 'paragraph' && $p.parent.content.size === 0 && $p.depth > 0) {
          const item = $p.depth >= 2 ? $p.node($p.depth - 1) : null
          const inItem = item && (item.type.name === 'listItem' || item.type.name === 'taskItem')
          if (inItem && item.childCount === 1) tr.delete($p.before($p.depth - 1), $p.after($p.depth - 1))
          else if (!inItem) tr.delete($p.before(), $p.after())
        }
        view.dispatch(tr.setMeta('addToHistory', false))
      })

    const set = (view: EditorView, next: SlashTrigger | null) => {
      const a = storage.trigger
      if (a === next || (a && next && a.from === next.from && a.to === next.to && a.query === next.query)) return
      storage.trigger = next
      if (a && !next && a.origin === 'button' && a.query === '' && !settled) takeBack(view, a, block)
      if (!next) settled = false
      storage.listeners.forEach((l) => l())
    }

    const evaluate = (view: EditorView) => {
      // Mid-composition the text is not settled, so a menu does not open; one that is open follows it.
      if (view.composing && !storage.trigger) return
      const { state } = view
      const sel = state.selection
      if (!view.editable || !sel.empty) return set(view, null)
      const $from = sel.$from
      if (!$from.parent.isTextblock || $from.parent.type.spec.code || $from.marks().some((m) => m.type.name === 'code'))
        return set(view, null)
      // Only one list is open at a time: the page picker has the brackets.
      const picker = (editor.storage as unknown as { pageLinkPicker?: { trigger: unknown } }).pageLinkPicker
      if (picker?.trigger) return set(view, null)
      const before = $from.parent.textBetween(0, $from.parentOffset, undefined, '￼')
      const m = TRIGGER.exec(before) ?? TRIGGER_CJK.exec(before)
      if (!m) {
        dismissedAt = -1
        return set(view, null)
      }
      const from = $from.start() + before.length - m[1].length - 1
      if (from === dismissedAt) return set(view, null)
      if (!storage.trigger) {
        block = storage.pending?.block ?? false
        settled = false
      }
      const origin = storage.trigger ? storage.trigger.origin : storage.pending ? 'button' : 'typed'
      set(view, { from, to: sel.from, query: m[1], origin })
    }

    return [
      new Plugin({
        key,
        view: (view) => {
          storage.dismiss = () => {
            if (storage.trigger) dismissedAt = storage.trigger.from
            set(view, null)
          }
          storage.settle = (on = true) => {
            settled = on
          }
          evaluate(view)
          return {
            update: (v) => {
              evaluate(v)
              storage.pending = null
            },
            // (Also when the editor rebuilds its plugin views: whatever opens is found again by the next one.)
            destroy: () => {
              settled = true
              set(view, null)
            },
          }
        },
        props: {
          handleKeyDown: (view, e) => {
            if (!storage.trigger || !storage.onKey) return false
            // Keys of an input method (Enter that picks a candidate, arrows in its list) are not ours.
            if (view.composing || e.isComposing || e.keyCode === 229) return false
            return storage.onKey(e)
          },
          handleDOMEvents: {
            compositionend: (view) => {
              // The editor has read the composed text by the next turn.
              setTimeout(() => !view.isDestroyed && evaluate(view), 0)
              return false
            },
            blur: (view) => {
              set(view, null)
              return false
            },
          },
        },
      }),
    ]
  },
})

// Writes a `/` at the cursor, so the menu opens there: what the `+` buttons do. In a line that has text, a space
// goes first (a slash after a letter is not a trigger). Not in code, where a slash is just a slash.
export function openSlashMenu(editor: Editor): boolean {
  const { state } = editor
  const { $from } = state.selection
  if (!editor.isEditable || !$from.parent.isTextblock || $from.parent.type.spec.code) return false
  if ($from.marks().some((m) => m.type.name === 'code')) return false
  const before = $from.parent.textBetween(0, $from.parentOffset, undefined, '￼')
  const text = before === '' || /\s$/.test(before) ? '/' : ' /'
  slashOf(editor).arm(false)
  return editor.chain().focus().insertContentAt(state.selection.to, text).run()
}
