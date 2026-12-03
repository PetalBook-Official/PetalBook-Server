import { useCallback, useEffect, useRef, useState, useSyncExternalStore } from 'react'
import type { Editor } from '@tiptap/core'
import { useEditorState } from '@tiptap/react'
import { Bold, ChevronDown, Italic, Link2, MoreVertical, Plus, Redo2, Undo2 } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { scrollFadeClass, useScrollFade } from '@/components/ui/scroll-fade'
import { useFinePointer } from '@/hooks/use-fine-pointer'
import { readViewport, useKeyboardOpen, useViewportFrame, type ViewportBox } from '@/hooks/use-visual-viewport'
import { cn } from '@/lib/utils'
import { t } from '@/i18n'
import { UrlInput } from './BubbleToolbar'
import { BlockPanel } from './block/BlockPanel'
import { keepFocus } from './keepFocus'
import { blockHandleOf, outlineBlock } from './block/BlockHandle'
import { selectedBlock } from './block/blockOps'
import { openSlashMenu, slashOf } from './slash/slashMenu'

// On a phone the tools sit above the on-screen keyboard, in a bar pinned to the bottom of what is in view: the
// toolbar at the top of the page is out of sight there, and out of reach of a thumb. The `/` menu and the block
// menu open in a panel over the bar, not in a layer of their own: that would take the focus and the keyboard goes.
//
// All of it is placed by the visual viewport (what the keyboard has not covered), which is the only thing that
// knows where the keyboard is. It changes on every scroll while the keyboard is up: the bar and the panel are moved
// directly, once a frame, and nothing is drawn again for it.

export const BAR_HEIGHT = 48
const PANEL_MAX = 288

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

// The panel's height for a viewport: 45% of what is in view, at most 18rem.
const panelHeightFor = (box: ViewportBox) => Math.round(Math.min(box.height * 0.45, PANEL_MAX))

function scrollerOf(el: HTMLElement): HTMLElement | null {
  for (let p = el.parentElement; p; p = p.parentElement) {
    const o = getComputedStyle(p).overflowY
    if (o === 'auto' || o === 'scroll') return p
  }
  return null
}

// Keeps the line with the cursor above the bar (and the panel): the browser scrolls the cursor into the part of the
// page the keyboard leaves, and does not know of these. `inset` says how much of the bottom they cover now; `again`
// is a reason to look again (the panel opening or closing).
function useCaretAbove(editor: Editor, inset: () => number, again: unknown) {
  const reveal = useRef(() => {})
  useEffect(() => {
    let frame = 0
    const run = () => {
      cancelAnimationFrame(frame)
      frame = requestAnimationFrame(() => {
        const view = readViewport()
        if (editor.isDestroyed || !view) return
        let caret: { bottom: number }
        try {
          caret = editor.view.coordsAtPos(editor.state.selection.head)
        } catch {
          return
        }
        const limit = view.offsetTop + view.height - inset() - 8
        if (caret.bottom <= limit) return
        const scroller = scrollerOf(editor.view.dom)
        if (scroller) scroller.scrollBy({ top: caret.bottom - limit })
        else window.scrollBy({ top: caret.bottom - limit })
      })
    }
    reveal.current = run
    editor.on('selectionUpdate', run)
    editor.on('update', run)
    return () => {
      cancelAnimationFrame(frame)
      editor.off('selectionUpdate', run)
      editor.off('update', run)
    }
  }, [editor, inset])
  useEffect(() => reveal.current(), [again])
  // The keyboard opening or the page scrolling under it is a reason to look again.
  useViewportFrame(() => reveal.current())
}

function BarButton({
  editor,
  label,
  active,
  expanded,
  disabled,
  onClick,
  children,
}: {
  editor: Editor
  label: string
  active?: boolean
  expanded?: boolean
  disabled?: boolean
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
      className={cn('size-11 shrink-0', active || expanded ? 'bg-muted text-foreground' : 'text-muted-foreground')}
    >
      {children}
    </Button>
  )
}

export function KeyboardBar({ editor, onDock }: { editor: Editor; onDock: (el: HTMLElement | null) => void }) {
  const barRef = useRef<HTMLDivElement>(null)
  const panelRef = useRef<HTMLDivElement>(null)
  const panelHeight = useRef(0)
  const fine = useFinePointer()
  const fade = useRef<HTMLDivElement>(null)
  useScrollFade(fade)
  const [linkOpen, setLinkOpen] = useState(false)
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
  // (A hardware keyboard's Ctrl+/ on a touch device opens it here too; a mouse has the menu beside the block.)
  const blockOpen = asked === 'bar' || (asked === 'keyboard' && !fine)
  const panelOpen = blockOpen || slashOpen
  const panelOpenRef = useRef(panelOpen)
  useEffect(() => {
    panelOpenRef.current = panelOpen
  }, [panelOpen])

  // Where the bar and the panel are: moved here, by the viewport, not drawn again.
  useViewportFrame((box) => {
    const top = box.offsetTop + box.height - BAR_HEIGHT
    const height = panelHeightFor(box)
    panelHeight.current = height
    const place = (el: HTMLElement | null, y: number, h: number) => {
      if (!el) return
      el.style.top = `${y}px`
      el.style.left = `${box.offsetLeft}px`
      el.style.width = `${box.width}px`
      el.style.height = `${h}px`
    }
    place(barRef.current, top, BAR_HEIGHT)
    place(panelRef.current, top - height, height)
  })
  const inset = useCallback(() => BAR_HEIGHT + (panelOpenRef.current ? panelHeight.current : 0), [])
  useCaretAbove(editor, inset, panelOpen)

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

  // The block the panel is about is drawn with an outline; it and the menu are gone with the bar.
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

  const closeBlock = () => handle.set({ menu: null })

  return (
    <>
      <div
        ref={panelRef}
        data-editor-bar
        className={cn(
          'fixed z-45 overflow-hidden border-t bg-popover text-popover-foreground shadow-md',
          !panelOpen && 'hidden',
        )}
      >
        {/* The `/` menu draws its list here. */}
        <div ref={onDock} className={cn('h-full', blockOpen && 'hidden')} />
        {blockOpen && <BlockPanel editor={editor} onClose={closeBlock} />}
      </div>
      <div
        data-editor-bar
        role="toolbar"
        aria-label={t.keyboardBar.label}
        ref={barRef}
        className="fixed z-45 flex items-center border-t bg-background/95 backdrop-blur"
      >
        <div ref={fade} className={`${scrollFadeClass} flex min-w-0 flex-1 items-center gap-0.5 px-1`}>
          <BarButton
            editor={editor}
            label={t.toolbar.insert}
            disabled={!s.canInsert}
            onClick={() => {
              closeBlock()
              openSlashMenu(editor)
            }}
          >
            <Plus />
          </BarButton>
          <BarButton
            editor={editor}
            label={t.keyboardBar.block}
            expanded={blockOpen}
            disabled={!s.hasBlock}
            onClick={() => {
              if (slashOpen) slash.dismiss()
              handle.set({ menu: blockOpen ? null : 'bar' })
            }}
          >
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
                  className={cn('size-11 shrink-0', s.link ? 'bg-muted text-foreground' : 'text-muted-foreground')}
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
    </>
  )
}
