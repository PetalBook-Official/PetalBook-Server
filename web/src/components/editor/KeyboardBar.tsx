import { useEffect, useRef, useState, useSyncExternalStore } from 'react'
import type { Editor } from '@tiptap/core'
import type { Transaction } from '@tiptap/pm/state'
import { useEditorState } from '@tiptap/react'
import {
  ArrowDown,
  ArrowLeft,
  ArrowUp,
  Bold,
  ChevronDown,
  Copy,
  Italic,
  Link2,
  MoreVertical,
  Plus,
  Redo2,
  Replace,
  Trash2,
  Undo2,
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
import { openSlashMenu, slashOf } from './slash/slashMenu'

// On a phone the tools sit above the on-screen keyboard: the toolbar at the top of the page is out of sight there,
// and out of reach of a thumb. The bar is the last row of the page's shell, which is laid out inside what the
// keyboard leaves in view (keyboardShell.ts): it is in the normal flow, and nothing places it by script.
//
// ⋮ turns the bar itself into the block's actions, for the block with the cursor (outlined while it lasts). The `/`
// menu and "Turn into" open a list in the row above the bar, as tall as what is in it. None of this is a layer of
// its own (a menu, a dialog, a sheet): that would take the focus, and the keyboard would go.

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
// shell taking the page in), the phone turning, the list opening above the bar. Typing and the block's moves
// scroll it into view themselves (the editor scrolls the scroller, whose bottom is the top of the bar), so this
// runs only on those changes of size, never on a scroll.
function useCaretInView(editor: Editor, listOpen: boolean) {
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
        const below = caret.bottom - (box.bottom - 8)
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
  useEffect(() => reveal.current(), [listOpen])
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
  const blockMode = asked === 'bar' || (asked === 'keyboard' && !fine)
  const [turnOpen, setTurnOpen] = useState(false)
  if (turnOpen && !blockMode) setTurnOpen(false)
  const listOpen = slashOpen || (blockMode && turnOpen)
  useCaretInView(editor, listOpen)

  const endBlockMode = () => handle.set({ menu: null })
  const escape = () => {
    if (turnOpen) setTurnOpen(false)
    else endBlockMode()
  }
  const escapeRef = useRef(escape)
  useEffect(() => {
    escapeRef.current = escape
  })

  // The block the actions are about is outlined; the mode ends with the bar (the keyboard closing, the page left).
  useEffect(() => {
    outlineBlock(editor, blockMode)
    return () => outlineBlock(editor, false)
  }, [editor, blockMode])
  useEffect(
    () => () => {
      if (blockHandleOf(editor).state.menu) blockHandleOf(editor).set({ menu: null })
    },
    [editor],
  )
  // It also ends when the cursor leaves the block (a tap elsewhere, Enter that starts a new block, `/` typed),
  // though not when the block is moved by its own actions, and on Escape.
  useEffect(() => {
    if (!blockMode) return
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
      escapeRef.current()
    }
    const dom = editor.view.dom
    editor.on('transaction', onTransaction)
    dom.addEventListener('keydown', onKey, true)
    return () => {
      editor.off('transaction', onTransaction)
      dom.removeEventListener('keydown', onKey, true)
    }
  }, [editor, blockMode])
  useEffect(() => {
    if (slashOpen && blockHandleOf(editor).state.menu) blockHandleOf(editor).set({ menu: null })
  }, [editor, slashOpen])

  return (
    <div
      data-editor-bar
      className="flex flex-col"
      onKeyDown={(e) => {
        if (e.key === 'Escape' && blockMode) {
          e.preventDefault()
          escape()
        }
      }}
    >
      {/* The row above the bar: the `/` menu or "Turn into", as tall as its rows, up to 45% of what is in view and
          at most 18rem; nothing at all while neither is open. */}
      <div
        data-keyboard-list
        className={cn(
          'flex max-h-[min(calc(var(--vvh,100dvh)*0.45),18rem)] flex-col overflow-hidden border-t bg-popover text-popover-foreground shadow-md',
          // (It comes up from the bar; a display that changes starts the animation again each time it opens.)
          listOpen ? 'pb-bar-list-up' : 'hidden',
        )}
      >
        {/* The `/` menu draws its list here. */}
        <div ref={onDock} className={cn('flex min-h-0 flex-col', !slashOpen && 'hidden')} />
        {blockMode && turnOpen && <TurnList editor={editor} onDone={endBlockMode} />}
      </div>
      <div
        role="toolbar"
        aria-label={t.keyboardBar.label}
        className="flex h-12 touch-pan-x items-center overflow-hidden border-t bg-background/95 backdrop-blur"
      >
        {blockMode ? (
          <BlockRow editor={editor} turnOpen={turnOpen} onTurn={() => setTurnOpen((o) => !o)} onBack={endBlockMode} />
        ) : (
          <MainRow
            editor={editor}
            onInsert={() => {
              endBlockMode()
              openSlashMenu(editor)
            }}
            onBlock={() => {
              if (slashOpen) slash.dismiss()
              handle.set({ menu: 'bar' })
            }}
          />
        )}
      </div>
    </div>
  )
}

function MainRow({ editor, onInsert, onBlock }: { editor: Editor; onInsert: () => void; onBlock: () => void }) {
  const fade = useRef<HTMLDivElement>(null)
  useScrollFade(fade)
  const [linkOpen, setLinkOpen] = useState(false)
  const s = useEditorState({
    editor,
    selector: ({ editor: e }) => ({
      bold: e.isActive('bold'),
      italic: e.isActive('italic'),
      link: e.isActive('link'),
      href: (e.getAttributes('link').href as string | undefined) ?? '',
      canMark: e.can().toggleBold(),
      canLink: e.can().setLink({ href: 'https://example.com' }) && (!e.state.selection.empty || e.isActive('link')),
      canUndo: e.can().undo(),
      canRedo: e.can().redo(),
      hasBlock: selectedBlock(e.state) !== null,
      canInsert: !e.isActive('codeBlock') && !e.isActive('code'),
    }),
  })
  return (
    // (Each row comes in from its own side: the block's actions from the right, this one back from the left.)
    <div className="pb-bar-from-left flex min-w-0 flex-1 items-center">
      <div ref={fade} className={`${scrollFadeClass} flex min-w-0 flex-1 items-center gap-0.5 px-1`}>
        <BarButton editor={editor} label={t.toolbar.insert} disabled={!s.canInsert} onClick={onInsert}>
          <Plus />
        </BarButton>
        <BarButton editor={editor} label={t.keyboardBar.block} disabled={!s.hasBlock} onClick={onBlock}>
          <MoreVertical />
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
      {/* Always in reach, at the end. */}
      <div className="shrink-0 border-l px-1">
        <BarButton editor={editor} label={t.keyboardBar.done} onClick={() => editor.commands.blur()}>
          <ChevronDown />
        </BarButton>
      </div>
    </div>
  )
}

// The bar as the block's actions. Move up and Move down can be pressed again and again and keep it; Duplicate,
// Delete and a choice of "Turn into" go back to the ordinary bar.
function BlockRow({
  editor,
  turnOpen,
  onTurn,
  onBack,
}: {
  editor: Editor
  turnOpen: boolean
  onTurn: () => void
  onBack: () => void
}) {
  const fade = useRef<HTMLDivElement>(null)
  useScrollFade(fade)
  const s = useEditorState({
    editor,
    selector: ({ editor: e }) => {
      const block = selectedBlock(e.state)
      if (!block) return { has: false, up: false, down: false, turn: false }
      return {
        has: true,
        up: canMove(e.state.doc, block, -1),
        down: canMove(e.state.doc, block, 1),
        turn: canTurn(block) && turnChoices(e, block).length > 0,
      }
    },
  })
  const act = (action: BlockAction, then?: () => void) => () => {
    const block = selectedBlock(editor.state)
    if (block) actOnBlock(editor, block, action)
    then?.()
  }
  return (
    <div role="group" aria-label={t.keyboardBar.panel} className="pb-bar-from-right flex min-w-0 flex-1 items-center">
      <div ref={fade} className={`${scrollFadeClass} flex min-w-0 flex-1 items-center gap-0.5 px-1`}>
        <BarButton editor={editor} label={t.keyboardBar.back} onClick={onBack}>
          <ArrowLeft />
        </BarButton>
        <BarButton editor={editor} label={t.block.moveUp} disabled={!s.has || !s.up} onClick={act('up')}>
          <ArrowUp />
        </BarButton>
        <BarButton editor={editor} label={t.block.moveDown} disabled={!s.has || !s.down} onClick={act('down')}>
          <ArrowDown />
        </BarButton>
        <BarButton editor={editor} label={t.block.duplicate} disabled={!s.has} onClick={act('duplicate', onBack)}>
          <Copy />
        </BarButton>
        {s.turn && (
          <BarButton editor={editor} label={t.block.turnInto} expanded={turnOpen} onClick={onTurn}>
            <Replace />
          </BarButton>
        )}
      </div>
      {/* Delete is last and set apart from the rest, where Done is in the ordinary bar. It is one tap: Undo, in the
          ordinary bar, brings the block back, and a question first would make every delete two taps. */}
      <div className="ml-2 shrink-0 border-l px-1">
        <BarButton
          editor={editor}
          label={t.block.delete}
          disabled={!s.has}
          className="text-destructive"
          onClick={act('delete', onBack)}
        >
          <Trash2 />
        </BarButton>
      </div>
    </div>
  )
}

// What the block with the cursor can be turned into, in the row above the bar: one row of 44px for each.
function TurnList({ editor, onDone }: { editor: Editor; onDone: () => void }) {
  const ids = useEditorState({
    editor,
    selector: ({ editor: e }) => {
      const block = selectedBlock(e.state)
      return block && canTurn(block) ? turnChoices(e, block).map((c) => c.id) : []
    },
  })
  return (
    <div
      role="group"
      aria-label={t.block.turnInto}
      className="min-h-0 overflow-y-auto overscroll-contain p-1"
      onMouseDown={(e) => e.preventDefault()}
    >
      {COMMANDS.filter((c) => ids.includes(c.id)).map((c) => (
        <button
          key={c.id}
          type="button"
          {...keepFocus(editor)}
          onClick={() => {
            const block = selectedBlock(editor.state)
            if (block) turnInto(editor, c, block.pos)
            onDone()
          }}
          className="flex min-h-11 w-full items-center rounded-md px-3 text-left text-sm text-foreground transition-colors duration-150 active:bg-accent"
        >
          <span className="min-w-0 flex-1 truncate">{labelOf(c)}</span>
        </button>
      ))}
    </div>
  )
}
