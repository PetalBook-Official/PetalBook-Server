import { useCallback, useEffect, useRef, useState, useSyncExternalStore } from 'react'
import type { Editor } from '@tiptap/core'
import { ArrowDown, ArrowUp, Copy, GripVertical, Plus, Trash2 } from 'lucide-react'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuShortcut,
  DropdownMenuSub,
  DropdownMenuSubContent,
  DropdownMenuSubTrigger,
} from '@/components/ui/dropdown-menu'
import { DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { useFinePointer } from '@/hooks/use-fine-pointer'
import { t } from '@/i18n'
import { COMMANDS, canTurnInto, isCurrent, labelOf, turnInto } from '../slash/commands'
import { openSlashMenu, slashOf } from '../slash/slashMenu'
import { shortcutText } from '../shortcuts'
import { addBlockAfter, blockAt, canMove, selectedBlock, stillThere, type Block } from './blockOps'
import { BLOCK_MIME, actOnBlock, blockHandleOf, endBlockDrag, outlineBlock, startBlockDrag } from './BlockHandle'

// What stands in the left margin of the block under the pointer: a `+` that adds a block below and a grip that opens
// the block's menu and drags the block. Drawn in a layer above the page, not in the document, only for a pointer
// that hovers; a touch screen has the bar above the keyboard. The block's menu by the keyboard (Mod-/) is there for
// every pointer: on a touch screen with a keyboard of its own it opens beside the block with the cursor.

const WIDTH = 44
const HEIGHT = 24
const TEXT = 'p, h1, h2, h3, h4, h5, h6'

interface Layout {
  top: number
  left: number
}

// The nearest ancestor that scrolls vertically.
function scrollerOf(el: HTMLElement): HTMLElement | null {
  for (let p = el.parentElement; p; p = p.parentElement) {
    const o = getComputedStyle(p).overflowY
    if (o === 'auto' || o === 'scroll') return p
  }
  return null
}

// The block an element is the drawing of, as the document has it now; null when it is gone.
function blockOfElement(editor: Editor, el: HTMLElement): Block | null {
  if (!el.isConnected || !editor.view.dom.contains(el)) return null
  try {
    return blockAt(editor.state.doc.resolve(editor.view.posAtDOM(el, 0)))
  } catch {
    return null
  }
}

// This editor's own toolbar (another editor on the page, or the bar above a phone's keyboard, is not it): the
// nearest one around the editor's text.
function toolbarOf(editor: Editor): HTMLElement | null {
  for (let p = editor.view.dom.parentElement; p; p = p.parentElement) {
    const found = p.querySelector<HTMLElement>('[data-editor-toolbar]')
    if (found) return found
  }
  return null
}

// Where the handle goes for a block: level with its first line, in the margin. Null when that line is out of
// sight (under the toolbar or the edge of the scroll area).
function place(editor: Editor, el: HTMLElement): Layout | null {
  const rect = el.getBoundingClientRect()
  const text = el.matches(TEXT) ? el : el.matches('li, blockquote') ? el.querySelector<HTMLElement>(TEXT) : null
  const line = text?.getBoundingClientRect() ?? rect
  const height = text ? parseFloat(getComputedStyle(text).lineHeight) || line.height : HEIGHT
  const top = line.top + (Math.min(height, line.height || height) - HEIGHT) / 2
  const edge = editor.view.dom.getBoundingClientRect().left
  const clip = scrollerOf(editor.view.dom)?.getBoundingClientRect()
  const bar = toolbarOf(editor)?.getBoundingClientRect().bottom ?? 0
  const clipTop = Math.max(clip?.top ?? 0, bar)
  if (top + HEIGHT < clipTop || top > (clip?.bottom ?? window.innerHeight)) return null
  // A table has handles of its own on its left edge: this one is beside them.
  const table = el.classList.contains('tableWrapper') || el instanceof HTMLTableElement
  return { top, left: Math.max((clip?.left ?? 0) + 2, edge - WIDTH - 2 - (table ? 24 : 0)) }
}

export const canTurn = (block: Block) =>
  block.kind === 'item' || block.node.type.name === 'paragraph' || block.node.type.name === 'heading'

// `bar` says the bar above a phone's keyboard is up: on a touch screen the bar itself has the block's actions then.
export function BlockHandleLayer({ editor, bar = false }: { editor: Editor; bar?: boolean }) {
  const fine = useFinePointer()
  return <Handles editor={editor} hover={fine} keys={fine || !bar} />
}

// `hover`: the handle is drawn beside the block under the pointer. `keys`: Mod-/ opens the menu here.
function Handles({ editor, hover, keys }: { editor: Editor; hover: boolean; keys: boolean }) {
  const hovered = useRef<HTMLElement | null>(null)
  const hideTimer = useRef<ReturnType<typeof setTimeout>>(undefined)
  const frame = useRef(0)
  const dragging = useRef(false)
  // What is drawn: the element of the block the handle is for, and where the handle goes.
  const [shown, setShown] = useState<{ el: HTMLElement; layout: Layout } | null>(null)
  // The block of the open menu: it stays where it is while the menu is open, whatever the pointer does.
  const [menu, setMenu] = useState<{ block: Block } | null>(null)
  const menuRef = useRef(menu)
  useEffect(() => {
    menuRef.current = menu
  }, [menu])
  const wasOpen = useRef(false)

  const handle = blockHandleOf(editor)
  const asked = useSyncExternalStore(
    (cb) => {
      handle.listeners.add(cb)
      return () => void handle.listeners.delete(cb)
    },
    () => handle.state.menu,
  )

  const refresh = useCallback(() => {
    cancelAnimationFrame(frame.current)
    frame.current = requestAnimationFrame(() => {
      if (!editor.isEditable) return setShown(null)
      let el: HTMLElement | null = null
      if (menuRef.current) {
        const there = stillThere(editor.state.doc, menuRef.current.block)
        const dom = there ? editor.view.nodeDOM(there.pos) : null
        el = dom instanceof HTMLElement ? dom : null
      } else if (hovered.current?.isConnected) el = hovered.current
      const layout = el && blockOfElement(editor, el) ? place(editor, el) : null
      const next = el && layout ? { el, layout } : null
      setShown((prev) =>
        prev?.el === next?.el && prev?.layout.top === next?.layout.top && prev?.layout.left === next?.layout.left
          ? prev
          : next,
      )
    })
  }, [editor])

  useEffect(() => {
    const root = editor.view.dom
    const cancelHide = () => clearTimeout(hideTimer.current)
    const scheduleHide = () => {
      cancelHide()
      hideTimer.current = setTimeout(() => {
        if (menuRef.current || dragging.current) return
        hovered.current = null
        refresh()
      }, 300)
    }
    const onMove = (e: MouseEvent) => {
      if (menuRef.current || dragging.current || !editor.isEditable) return
      cancelHide()
      const hit = editor.view.posAtCoords({ left: e.clientX, top: e.clientY })
      if (!hit) return
      const block = blockAt(editor.state.doc.resolve(hit.pos))
      const dom = block ? editor.view.nodeDOM(block.pos) : null
      if (dom instanceof HTMLElement && dom !== hovered.current) {
        hovered.current = dom
        refresh()
      }
    }
    if (hover) {
      root.addEventListener('mousemove', onMove)
      root.addEventListener('mouseleave', scheduleHide)
    } else {
      hovered.current = null
      refresh()
    }
    editor.on('transaction', refresh)
    editor.on('update', refresh)
    window.addEventListener('scroll', refresh, { capture: true, passive: true })
    window.addEventListener('resize', refresh)
    return () => {
      root.removeEventListener('mousemove', onMove)
      root.removeEventListener('mouseleave', scheduleHide)
      editor.off('transaction', refresh)
      editor.off('update', refresh)
      window.removeEventListener('scroll', refresh, { capture: true })
      window.removeEventListener('resize', refresh)
      cancelHide()
      cancelAnimationFrame(frame.current)
    }
  }, [editor, refresh, hover])

  const open = (block: Block) => {
    setMenu({ block })
    refresh()
  }
  const close = useCallback(() => {
    setMenu(null)
    if (blockHandleOf(editor).state.menu) blockHandleOf(editor).set({ menu: null })
    outlineBlock(editor, false)
    refresh()
  }, [editor, refresh])

  // Mod-/ asks for the menu of the block with the cursor.
  if (asked === 'keyboard' && !menu && keys) {
    const block = selectedBlock(editor.state)
    if (block) setMenu({ block })
  }
  useEffect(() => {
    if (asked === 'keyboard') refresh()
  }, [asked, refresh])

  // The page cannot be written any more: the menu goes.
  useEffect(() => {
    const onUpdate = () => {
      if (!editor.isEditable) close()
    }
    editor.on('transaction', onUpdate)
    return () => void editor.off('transaction', onUpdate)
  }, [editor, close])

  if (!shown || !editor.isEditable) return null
  const { layout } = shown

  // The block the handle is for, as the document has it now.
  const current = (): Block | null => {
    const known = menu?.block
    if (known) return stillThere(editor.state.doc, known)
    return blockOfElement(editor, shown.el)
  }

  const addBelow = () => {
    const block = current()
    if (!block) return
    const empty =
      block.node.textContent === '' &&
      (block.kind === 'item' ? block.node.childCount === 1 : block.node.type.name === 'paragraph')
    if (empty) {
      editor
        .chain()
        .focus()
        .setTextSelection(block.pos + (block.kind === 'item' ? 2 : 1))
        .run()
      openSlashMenu(editor)
      return
    }
    slashOf(editor).arm(true)
    const tr = editor.state.tr
    if (addBlockAfter(tr, block, '/')) {
      editor.view.dispatch(tr.scrollIntoView())
      editor.view.focus()
    }
  }

  const act = (action: 'up' | 'down' | 'duplicate' | 'delete') => {
    const block = current()
    if (block) actOnBlock(editor, block, action)
  }

  const block = current()
  const turnable = block && canTurn(block) ? turnChoices(editor, block) : []

  return (
    <div className="pointer-events-none fixed inset-0 z-10" onMouseEnter={() => clearTimeout(hideTimer.current)}>
      <div
        role="group"
        className="pointer-events-auto absolute flex items-center"
        style={{ left: layout.left, top: layout.top, width: WIDTH, height: HEIGHT }}
        onMouseLeave={() => {
          // Back to the pointer: the handle goes when it has left both the text and this.
          clearTimeout(hideTimer.current)
          hideTimer.current = setTimeout(() => {
            if (menuRef.current || dragging.current) return
            hovered.current = null
            refresh()
          }, 300)
        }}
      >
        {hover && (
          <button
            type="button"
            tabIndex={-1}
            aria-label={t.block.add}
            title={t.block.add}
            onMouseDown={(e) => e.preventDefault()}
            onClick={addBelow}
            className="flex h-6 w-5 items-center justify-center rounded-md text-muted-foreground outline-none hover:bg-muted hover:text-foreground"
          >
            <Plus className="size-4" />
          </button>
        )}
        <DropdownMenu
          open={menu !== null}
          onOpenChange={(next, details) => {
            // The menu opens on the click, so that a press that becomes a drag does not open it.
            if (details.reason === 'trigger-press') return
            if (!next) close()
          }}
        >
          <DropdownMenuTrigger
            nativeButton={false}
            render={
              <span
                role="button"
                tabIndex={-1}
                draggable={hover}
                // Without a pointer that hovers there is no handle to see: only where the menu opens from.
                aria-hidden={hover ? undefined : true}
                aria-label={t.block.handle}
                aria-keyshortcuts="Control+/"
                title={t.block.handleHint}
                onPointerDown={() => (wasOpen.current = menu !== null)}
                onClick={() => {
                  const b = current()
                  if (wasOpen.current) close()
                  else if (b) open(b)
                }}
                onDragStart={(e) => {
                  const b = current()
                  const el = shown.el
                  if (!b || !el) return e.preventDefault()
                  dragging.current = true
                  e.dataTransfer.effectAllowed = 'move'
                  // Only under a type of its own: as text the title, the source pane or another field would take a
                  // copy of the block, and it would be both there and here.
                  e.dataTransfer.setData(BLOCK_MIME, '1')
                  const box = el.getBoundingClientRect()
                  e.dataTransfer.setDragImage?.(el, 0, Math.min(20, box.height / 2))
                  startBlockDrag(editor, b)
                }}
                onDragEnd={() => {
                  dragging.current = false
                  endBlockDrag(editor)
                  refresh()
                }}
                className={`flex h-6 w-5 cursor-grab items-center justify-center rounded-md text-muted-foreground outline-none hover:bg-muted hover:text-foreground aria-expanded:bg-muted aria-expanded:text-foreground ${hover ? '' : 'invisible'}`}
              />
            }
          >
            <GripVertical className="size-4" />
          </DropdownMenuTrigger>
          <DropdownMenuContent align="start" side="right" className="min-w-48" finalFocus={() => editor.view.dom}>
            {turnable.length > 0 && (
              <>
                <DropdownMenuSub>
                  <DropdownMenuSubTrigger>{t.block.turnInto}</DropdownMenuSubTrigger>
                  <DropdownMenuSubContent className="min-w-44">
                    {turnable.map((c) => (
                      <DropdownMenuItem
                        key={c.id}
                        onClick={() => {
                          const b = current()
                          if (b) turnInto(editor, c, b.pos)
                        }}
                      >
                        {labelOf(c)}
                      </DropdownMenuItem>
                    ))}
                  </DropdownMenuSubContent>
                </DropdownMenuSub>
                <DropdownMenuSeparator />
              </>
            )}
            <DropdownMenuItem onClick={() => act('duplicate')}>
              <Copy />
              {t.block.duplicate}
            </DropdownMenuItem>
            <DropdownMenuItem disabled={!block || !canMove(editor.state.doc, block, -1)} onClick={() => act('up')}>
              <ArrowUp />
              {t.block.moveUp}
              <DropdownMenuShortcut>{shortcutText('Mod-Shift-ArrowUp')}</DropdownMenuShortcut>
            </DropdownMenuItem>
            <DropdownMenuItem disabled={!block || !canMove(editor.state.doc, block, 1)} onClick={() => act('down')}>
              <ArrowDown />
              {t.block.moveDown}
              <DropdownMenuShortcut>{shortcutText('Mod-Shift-ArrowDown')}</DropdownMenuShortcut>
            </DropdownMenuItem>
            <DropdownMenuSeparator />
            <DropdownMenuItem variant="destructive" onClick={() => act('delete')}>
              <Trash2 />
              {t.block.delete}
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
    </div>
  )
}

// What the block can be turned into: the items that apply, without the one it already is.
export function turnChoices(editor: Editor, block: Block) {
  const parent = editor.state.doc.resolve(block.pos).parent
  return COMMANDS.filter(
    (c) => c.group === 'turn' && !isCurrent(c, block.node, parent) && canTurnInto(editor, c, block.pos),
  )
}
