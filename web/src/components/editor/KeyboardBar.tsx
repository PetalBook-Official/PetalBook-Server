import { Component, useEffect, useRef, useState, useSyncExternalStore, type ReactNode } from 'react'
import type { Editor } from '@tiptap/core'
import type { Transaction } from '@tiptap/pm/state'
import { useEditorState } from '@tiptap/react'
import {
  ArrowDown,
  ArrowUp,
  Bold,
  ChevronDown,
  Copy,
  Italic,
  Link2,
  MoreVertical,
  Plus,
  Redo2,
  Trash2,
  Undo2,
  X,
} from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { scrollFadeClass, useScrollFade } from '@/components/ui/scroll-fade'
import { useFinePointer } from '@/hooks/use-fine-pointer'
import { useKeyboardOpen } from '@/hooks/use-visual-viewport'
import { cn } from '@/lib/utils'
import { t } from '@/i18n'
import { UrlInput } from './BubbleToolbar'
import { keepFocus } from './keepFocus'
import { BLOCK_ACTION_META, actOnBlock, blockHandleOf, outlineBlock, type BlockAction } from './block/BlockHandle'
import { canTurn, turnChoices } from './block/BlockHandleLayer'
import { canMove, selectedBlock } from './block/blockOps'
import { COMMANDS, labelOf, turnInto } from './slash/commands'
import { COMMAND_ICONS } from './slash/SlashMenu'
import { useSwipeHint } from './swipeHint'
import { openSlashMenu, slashOf } from './slash/slashMenu'

// On a phone the tools sit above the on-screen keyboard: the toolbar at the top of the page is out of sight there,
// and out of reach of a thumb. The bar is the last row of the page's shell, which is laid out inside what the
// keyboard leaves in view (keyboardShell.ts): it is in the normal flow, and nothing places it by script.
//
// The bar is one row that is swiped sideways; what does not fit a row comes up from the bottom as a sheet over the
// page, in the bar's own colour so that it reads as the bar grown taller: what can be inserted (+, or a typed `/`), and the actions of the block with the cursor (⋮, at the end of
// the bar; the block is outlined while it lasts). A sheet is drawn over the bar and never takes the focus: the
// keyboard stays up under it, so typing goes on filtering what + lists, and nothing jumps when it closes.

// Whether the editor is being written in: it has the focus (or something of the bar, a box for a link, does).
function useEditing(editor: Editor | null): boolean {
  const [editing, setEditing] = useState(false)
  useEffect(() => {
    if (!editor) return
    let timer: ReturnType<typeof setTimeout> | undefined
    const check = () => {
      clearTimeout(timer)
      // Focus is between two elements for a moment when it moves; what it settled on is what counts.
      timer = setTimeout(() => {
        setEditing(!editor.isDestroyed && (editor.isFocused || !!document.activeElement?.closest('[data-editor-bar]')))
      }, 0)
    }
    editor.on('focus', check)
    editor.on('blur', check)
    document.addEventListener('focusin', check)
    document.addEventListener('focusout', check)
    return () => {
      clearTimeout(timer)
      editor.off('focus', check)
      editor.off('blur', check)
      document.removeEventListener('focusin', check)
      document.removeEventListener('focusout', check)
    }
  }, [editor])
  return editing
}

// Whether the bar is up: the keyboard is, and the editor is being written in.
export function useKeyboardBar(editor: Editor | null): boolean {
  const keyboard = useKeyboardOpen()
  const editing = useEditing(editor)
  return !!editor && editing && keyboard && editor.isEditable
}

// The line with the cursor stays in view when the page's scroller gets shorter under it: the keyboard opening (the
// shell taking the page in), the phone turning, and when a sheet comes up over the end of the page. Typing and the block's moves
// scroll it into view themselves (the editor scrolls the scroller, whose bottom is the top of the bar), so this
// runs only on those changes of size, never on a scroll.
function useCaretInView(editor: Editor, sheetOpen: boolean) {
  const reveal = useRef(() => {})
  useEffect(() => {
    let frame = 0
    const scroller = editor.view.dom.closest<HTMLElement>('[data-keyboard-scroller]')
    reveal.current = () => {
      cancelAnimationFrame(frame)
      frame = requestAnimationFrame(() => {
        if (editor.isDestroyed || !scroller) return
        let caret: { top: number; bottom: number }
        try {
          caret = editor.view.coordsAtPos(editor.state.selection.head)
        } catch {
          return
        }
        const box = scroller.getBoundingClientRect()
        // A sheet that is up covers the end of the page: the line is kept above it, where there is room.
        const sheet = document.querySelector('[data-keyboard-list]:not(.hidden)')?.getBoundingClientRect()
        const bottom = sheet && sheet.height > 0 ? Math.min(box.bottom, sheet.top) : box.bottom
        const below = caret.bottom - (bottom - 8)
        const above = box.top + 8 - caret.top
        if (below > 0) scroller.scrollTop += below
        else if (above > 0) scroller.scrollTop -= above
      })
    }
    // (Where there is no ResizeObserver, a test environment say, only the list opening is followed.)
    const ro = !scroller || typeof ResizeObserver === 'undefined' ? null : new ResizeObserver(() => reveal.current())
    if (scroller) ro?.observe(scroller)
    return () => {
      cancelAnimationFrame(frame)
      ro?.disconnect()
    }
  }, [editor])
  useEffect(() => reveal.current(), [sheetOpen])
}

// A sheet goes down as it came up. What was in it is gone the moment it closes (the `/` menu takes its list away,
// the block's actions end), so what goes down is a picture of it: a copy of the sheet as it stood just before the
// change, put in its place, slid away and removed. Nothing in the copy can be pressed or is read out.
class SheetExit extends Component<{ open: boolean; sheet: () => HTMLElement | null; children: ReactNode }> {
  getSnapshotBeforeUpdate(prev: { open: boolean }): HTMLElement | null {
    const el = this.props.sheet()
    if (!prev.open || this.props.open || !el?.parentElement) return null
    const ghost = el.cloneNode(true) as HTMLElement
    const from = el.querySelectorAll<HTMLElement>(SHEET_SCROLLERS)
    ghost.querySelectorAll<HTMLElement>(SHEET_SCROLLERS).forEach((g, i) => {
      g.dataset.scrollTop = String(from[i]?.scrollTop ?? 0)
    })
    return ghost
  }
  componentDidUpdate(_: unknown, __: unknown, ghost: HTMLElement | null) {
    const parent = this.props.sheet()?.parentElement
    if (!ghost || !parent) return
    ghost.removeAttribute('data-keyboard-list')
    ghost.setAttribute('data-keyboard-ghost', '')
    ghost.setAttribute('aria-hidden', 'true')
    ghost.inert = true
    for (const el of [ghost, ...ghost.querySelectorAll('[id]')]) el.removeAttribute('id')
    ghost.classList.remove('pb-bar-sheet-up', 'hidden')
    ghost.classList.add('pb-bar-sheet-down', 'pointer-events-none')
    parent.appendChild(ghost)
    ghost.querySelectorAll<HTMLElement>('[data-scroll-top]').forEach((g) => (g.scrollTop = Number(g.dataset.scrollTop)))
    const done = () => ghost.remove()
    ghost.addEventListener('animationend', done)
    // (Where no animation runs, or its end is never told.)
    setTimeout(done, 400)
  }
  render() {
    return this.props.children
  }
}

// What scrolls inside a sheet.
const SHEET_SCROLLERS = '[role="listbox"], [data-sheet-scroll]'

// While a sheet is up, a finger dragged on it or on the page behind it moves nothing but the sheet's own list,
// when that has more than fits. Left alone, the drag goes on to the document, which the phone pans under the
// keyboard and the shell puts back, again and again: the whole page twitches.
function useSheetTouch(root: React.RefObject<HTMLElement | null>, open: boolean) {
  useEffect(() => {
    const el = root.current
    if (!open || !el) return
    const onMove = (e: TouchEvent) => {
      const target = e.target instanceof Element ? e.target : null
      // (The bar itself is swiped sideways.)
      if (target?.closest('[role="toolbar"]')) return
      const scroller = target?.closest<HTMLElement>(SHEET_SCROLLERS)
      if (scroller && scroller.scrollHeight > scroller.clientHeight + 1) return
      if (e.cancelable) e.preventDefault()
    }
    el.addEventListener('touchmove', onMove, { passive: false })
    return () => el.removeEventListener('touchmove', onMove)
  }, [root, open])
}

function BarButton({
  editor,
  label,
  active,
  expanded,
  disabled,
  className,
  onClick,
  children,
}: {
  editor: Editor
  label: string
  active?: boolean
  expanded?: boolean
  disabled?: boolean
  className?: string
  onClick?: () => void
  children: React.ReactNode
}) {
  return (
    <Button
      type="button"
      variant="ghost"
      size="icon"
      aria-label={label}
      aria-pressed={active}
      aria-expanded={expanded}
      disabled={disabled}
      // A press on the bar does not take the focus from the text: the keyboard stays up.
      {...keepFocus(editor)}
      onClick={onClick}
      className={cn(
        // (A finger has no hover: the press itself has to show.)
        'size-11 shrink-0 transition-all active:scale-90 active:bg-muted',
        active || expanded ? 'bg-muted text-foreground' : 'text-muted-foreground',
        className,
      )}
    >
      {children}
    </Button>
  )
}

export function KeyboardBar({ editor, onDock }: { editor: Editor; onDock: (el: HTMLElement | null) => void }) {
  const fine = useFinePointer()
  const slash = slashOf(editor)
  const slashOpen = useSyncExternalStore(
    (cb) => {
      slash.listeners.add(cb)
      return () => void slash.listeners.delete(cb)
    },
    () => slash.trigger !== null,
  )
  const handle = blockHandleOf(editor)
  const asked = useSyncExternalStore(
    (cb) => {
      handle.listeners.add(cb)
      return () => void handle.listeners.delete(cb)
    },
    () => handle.state.menu,
  )
  // (A hardware keyboard's Ctrl+/ on a touch device asks for it too; a mouse has the menu beside the block.)
  const blockOpen = asked === 'bar' || (asked === 'keyboard' && !fine)
  const sheetOpen = slashOpen || blockOpen
  useCaretInView(editor, sheetOpen)
  const root = useRef<HTMLDivElement>(null)
  const sheet = useRef<HTMLDivElement>(null)
  useSheetTouch(root, sheetOpen)

  const closeBlock = () => handle.set({ menu: null })
  const closeSheet = () => {
    if (slashOpen) slash.dismiss()
    if (blockOpen) closeBlock()
  }

  // The block the actions are about is outlined; the sheet goes with the bar (the keyboard closing, the page left).
  useEffect(() => {
    outlineBlock(editor, blockOpen)
    return () => outlineBlock(editor, false)
  }, [editor, blockOpen])
  useEffect(
    () => () => {
      if (blockHandleOf(editor).state.menu) blockHandleOf(editor).set({ menu: null })
    },
    [editor],
  )
  // It also closes when the cursor leaves the block (Enter that starts a new block, `/` typed), and on Escape.
  useEffect(() => {
    if (!blockOpen) return
    let at = selectedBlock(editor.state)?.pos ?? null
    const onTransaction = ({ transaction }: { transaction: Transaction }) => {
      const now = selectedBlock(editor.state)?.pos ?? null
      if (transaction.getMeta(BLOCK_ACTION_META)) at = now
      else if (at !== null) at = transaction.mapping.map(at, 1)
      if (now === null || now !== at) blockHandleOf(editor).set({ menu: null })
    }
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return
      e.preventDefault()
      e.stopPropagation()
      blockHandleOf(editor).set({ menu: null })
    }
    const dom = editor.view.dom
    editor.on('transaction', onTransaction)
    dom.addEventListener('keydown', onKey, true)
    return () => {
      editor.off('transaction', onTransaction)
      dom.removeEventListener('keydown', onKey, true)
    }
  }, [editor, blockOpen])
  useEffect(() => {
    if (slashOpen && blockHandleOf(editor).state.menu) blockHandleOf(editor).set({ menu: null })
  }, [editor, slashOpen])

  return (
    <div
      ref={root}
      data-editor-bar
      className="relative flex flex-col"
      onKeyDown={(e) => {
        if (e.key === 'Escape' && blockOpen) {
          e.preventDefault()
          closeBlock()
        }
      }}
    >
      {/* A tap on the page behind a sheet closes it (without taking the focus from the text). The page is not
          dimmed: the browser's own row above the keyboard (iOS) cannot be, and would stand out bright under it. */}
      {sheetOpen && (
        <div
          data-keyboard-scrim
          aria-hidden
          className="fixed inset-0 z-40 touch-none"
          {...keepFocus(editor)}
          onClick={closeSheet}
        />
      )}
      {/* The sheet: over the bar, from the bottom of what is in view, as tall as what is in it and never taller
          than what the keyboard leaves (less a strip of the page, so it is plain there is a page behind). */}
      <SheetExit open={sheetOpen} sheet={() => sheet.current}>
        <div
          ref={sheet}
          data-keyboard-list
          className={cn(
            'absolute inset-x-0 bottom-0 z-50 flex max-h-[calc(var(--vvh,100dvh)-3.5rem)] flex-col overflow-hidden rounded-t-2xl border-t bg-background text-foreground shadow-[0_-4px_12px_-6px_rgb(0_0_0/0.12)]',
            // (A display that changes starts the animation again each time it opens.)
            sheetOpen ? 'pb-bar-sheet-up' : 'hidden',
          )}
        >
          <div className="flex shrink-0 items-center gap-2 pr-1 pl-4">
            <div className="min-w-0 flex-1 truncate text-sm font-medium">
              {blockOpen ? t.keyboardBar.panel : t.slash.label}
            </div>
            <BarButton editor={editor} label={t.keyboardBar.back} onClick={closeSheet}>
              <X />
            </BarButton>
          </div>
          {/* The `/` menu draws what can be inserted here. */}
          <div ref={onDock} className={cn('flex min-h-0 flex-col', !slashOpen && 'hidden')} />
          {blockOpen && <BlockSheet editor={editor} onDone={closeBlock} />}
        </div>
      </SheetExit>
      <div
        role="toolbar"
        aria-label={t.keyboardBar.label}
        className="flex h-12 touch-pan-x items-center border-t bg-background/95 backdrop-blur"
      >
        <MainRow
          editor={editor}
          blockOpen={blockOpen}
          onInsert={() => {
            closeBlock()
            openSlashMenu(editor)
          }}
          onBlock={() => {
            if (slashOpen) slash.dismiss()
            handle.set({ menu: 'bar' })
          }}
        />
      </div>
    </div>
  )
}

function MainRow({
  editor,
  blockOpen,
  onInsert,
  onBlock,
}: {
  editor: Editor
  blockOpen: boolean
  onInsert: () => void
  onBlock: () => void
}) {
  const fade = useRef<HTMLDivElement>(null)
  useScrollFade(fade)
  // That the row goes on past the edge has to show (swipeHint.ts).
  useSwipeHint(fade)
  const [linkOpen, setLinkOpen] = useState(false)
  const s = useEditorState({
    editor,
    selector: ({ editor: e }) => {
      const block = selectedBlock(e.state)
      return {
        bold: e.isActive('bold'),
        italic: e.isActive('italic'),
        link: e.isActive('link'),
        href: (e.getAttributes('link').href as string | undefined) ?? '',
        canMark: e.can().toggleBold(),
        canLink: e.can().setLink({ href: 'https://example.com' }) && (!e.state.selection.empty || e.isActive('link')),
        canUndo: e.can().undo(),
        canRedo: e.can().redo(),
        hasBlock: block !== null,
        up: block !== null && canMove(e.state.doc, block, -1),
        down: block !== null && canMove(e.state.doc, block, 1),
        canInsert: !e.isActive('codeBlock') && !e.isActive('code'),
      }
    },
  })
  const move = (action: BlockAction) => () => {
    const block = selectedBlock(editor.state)
    if (block) actOnBlock(editor, block, action)
  }
  return (
    <>
      {/* The row that is swiped sideways. */}
      <div ref={fade} className={`${scrollFadeClass} flex min-w-0 flex-1 items-center gap-0.5 px-1`}>
        <BarButton editor={editor} label={t.toolbar.insert} disabled={!s.canInsert} onClick={onInsert}>
          <Plus />
        </BarButton>
        <BarButton
          editor={editor}
          label={t.toolbar.bold}
          active={s.bold}
          disabled={!s.canMark}
          onClick={() => editor.chain().focus().toggleBold().run()}
        >
          <Bold />
        </BarButton>
        <BarButton
          editor={editor}
          label={t.toolbar.italic}
          active={s.italic}
          disabled={!s.canMark}
          onClick={() => editor.chain().focus().toggleItalic().run()}
        >
          <Italic />
        </BarButton>
        <Popover open={linkOpen} onOpenChange={setLinkOpen}>
          <PopoverTrigger
            disabled={!s.canLink}
            aria-label={t.toolbar.link}
            aria-pressed={s.link}
            onPointerDown={(e) => e.preventDefault()}
            onMouseDown={(e) => e.preventDefault()}
            render={
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className={cn(
                  'size-11 shrink-0 transition-all active:scale-90 active:bg-muted',
                  s.link ? 'bg-muted text-foreground' : 'text-muted-foreground',
                )}
              />
            }
          >
            <Link2 />
          </PopoverTrigger>
          <PopoverContent
            contain={false}
            side="top"
            align="start"
            data-editor-bar
            className="w-auto max-w-[calc(100vw-1rem)] flex-row items-center gap-0.5 p-1"
          >
            <UrlInput key={s.href} editor={editor} initial={s.href} autoFocus onDone={() => setLinkOpen(false)} />
          </PopoverContent>
        </Popover>
        {/* Moving the block is in the row, not in the sheet: it is pressed again and again, with the block in
            sight. */}
        <BarButton editor={editor} label={t.block.moveUp} disabled={!s.up} onClick={move('up')}>
          <ArrowUp />
        </BarButton>
        <BarButton editor={editor} label={t.block.moveDown} disabled={!s.down} onClick={move('down')}>
          <ArrowDown />
        </BarButton>
        <BarButton
          editor={editor}
          label={t.toolbar.undo}
          disabled={!s.canUndo}
          onClick={() => editor.chain().focus().undo().run()}
        >
          <Undo2 />
        </BarButton>
        <BarButton
          editor={editor}
          label={t.toolbar.redo}
          disabled={!s.canRedo}
          onClick={() => editor.chain().focus().redo().run()}
        >
          <Redo2 />
        </BarButton>
      </div>
      {/* Always in reach, at the end: more for this block, and the keyboard away. */}
      <div className="flex shrink-0 items-center border-l px-1">
        <BarButton
          editor={editor}
          label={t.keyboardBar.block}
          expanded={blockOpen}
          disabled={!s.hasBlock}
          onClick={onBlock}
        >
          <MoreVertical />
        </BarButton>
        <BarButton editor={editor} label={t.keyboardBar.done} onClick={() => editor.commands.blur()}>
          <ChevronDown />
        </BarButton>
      </div>
    </>
  )
}

// What the sheet lists for the block with the cursor: a copy of it, its removal, and what it can be turned into.
// Each closes the sheet. Delete is one tap: Undo, in the bar, brings the block back, and a question first would
// make every delete two taps.
function BlockSheet({ editor, onDone }: { editor: Editor; onDone: () => void }) {
  const s = useEditorState({
    editor,
    selector: ({ editor: e }) => {
      const block = selectedBlock(e.state)
      return {
        has: block !== null,
        // (Joined: the selector's value is compared as it is, and a new array each time would draw this again.)
        turn:
          block && canTurn(block)
            ? turnChoices(e, block)
                .map((c) => c.id)
                .join(' ')
            : '',
      }
    },
  })
  const ids = s.turn.split(' ')
  const act = (action: BlockAction) => () => {
    const block = selectedBlock(editor.state)
    if (block) actOnBlock(editor, block, action)
    onDone()
  }
  const row = 'flex min-h-11 flex-1 items-center justify-center gap-2 rounded-lg bg-muted/60 px-3 text-sm'
  const pressed = 'transition-[background-color,scale] duration-150 active:scale-[0.97] active:bg-accent'
  return (
    <div
      role="group"
      aria-label={t.keyboardBar.panel}
      data-sheet-scroll
      className="min-h-0 overflow-y-auto overscroll-contain px-2 pb-2"
      onMouseDown={(e) => e.preventDefault()}
    >
      <div className="flex gap-2">
        <button
          type="button"
          {...keepFocus(editor)}
          disabled={!s.has}
          onClick={act('duplicate')}
          className={cn(row, pressed)}
        >
          <Copy className="size-4 shrink-0 text-muted-foreground" />
          <span className="truncate">{t.block.duplicate}</span>
        </button>
        <button
          type="button"
          {...keepFocus(editor)}
          disabled={!s.has}
          onClick={act('delete')}
          className={cn(row, pressed, 'text-destructive')}
        >
          <Trash2 className="size-4 shrink-0" />
          <span className="truncate">{t.block.delete}</span>
        </button>
      </div>
      {s.turn !== '' && (
        <div role="group" aria-label={t.block.turnInto}>
          <div aria-hidden className="px-2 pt-3 pb-1 text-xs text-muted-foreground">
            {t.block.turnInto}
          </div>
          <div className="grid grid-cols-4 gap-0.5">
            {COMMANDS.filter((c) => ids.includes(c.id)).map((c) => {
              const Icon = COMMAND_ICONS[c.id]
              return (
                <button
                  key={c.id}
                  type="button"
                  {...keepFocus(editor)}
                  onClick={() => {
                    const block = selectedBlock(editor.state)
                    if (block) turnInto(editor, c, block.pos)
                    onDone()
                  }}
                  className={cn(
                    'flex min-h-16 flex-col items-center justify-center gap-1 rounded-md px-1 py-1.5 text-center text-xs leading-tight',
                    pressed,
                  )}
                >
                  <Icon className="size-5 shrink-0 text-muted-foreground" />
                  <span className="line-clamp-2 w-full break-words">{labelOf(c)}</span>
                </button>
              )
            })}
          </div>
        </div>
      )}
    </div>
  )
}
