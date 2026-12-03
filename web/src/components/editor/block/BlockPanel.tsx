import type { Editor } from '@tiptap/core'
import { useEditorState } from '@tiptap/react'
import { ArrowDown, ArrowUp, Copy, Trash2, type LucideIcon } from 'lucide-react'
import { cn } from '@/lib/utils'
import { t } from '@/i18n'
import { COMMANDS, labelOf, turnInto } from '../slash/commands'
import { canMove, selectedBlock } from './blockOps'
import { actOnBlock, type BlockAction } from './BlockHandle'
import { turnChoices } from './BlockHandleLayer'
import { keepFocus } from '../keepFocus'

// The block menu on a phone: in the panel above the keyboard, for the block with the cursor. It is not a menu in a
// layer of its own: taking the focus would put the keyboard away. The buttons keep the focus in the editor.

const row =
  'flex min-h-11 w-full items-center gap-2 rounded-md px-3 text-left text-sm text-foreground active:bg-accent disabled:opacity-40 disabled:active:bg-transparent'

function PanelButton({
  editor,
  label,
  icon: Icon,
  disabled,
  destructive,
  onClick,
}: {
  editor: Editor
  label: string
  icon?: LucideIcon
  disabled?: boolean
  destructive?: boolean
  onClick: () => void
}) {
  return (
    <button
      type="button"
      disabled={disabled}
      // The press does not take the focus from the text (the keyboard stays up).
      {...keepFocus(editor)}
      onClick={onClick}
      className={cn(row, destructive && 'text-destructive')}
    >
      {Icon && <Icon className="size-4 shrink-0" />}
      <span className="min-w-0 flex-1 truncate">{label}</span>
    </button>
  )
}

export function BlockPanel({ editor, onClose }: { editor: Editor; onClose: () => void }) {
  const s = useEditorState({
    editor,
    selector: ({ editor: e }) => {
      const block = selectedBlock(e.state)
      if (!block) return { has: false, up: false, down: false, turn: [] as string[] }
      const parent = e.state.doc.resolve(block.pos).parent
      const turnable = block.kind === 'item' || ['paragraph', 'heading'].includes(block.node.type.name)
      return {
        has: true,
        up: canMove(e.state.doc, block, -1),
        down: canMove(e.state.doc, block, 1),
        turn: turnable && parent ? turnChoices(e, block).map((c) => c.id) : [],
      }
    },
  })
  const act = (action: BlockAction, then?: () => void) => () => {
    const block = selectedBlock(editor.state)
    if (block) actOnBlock(editor, block, action)
    then?.()
  }
  return (
    <div
      role="group"
      aria-label={t.keyboardBar.panel}
      className="@container/panel h-full overflow-y-auto overscroll-contain p-1"
    >
      <div className="grid grid-cols-2 gap-x-1 @md/panel:grid-cols-4">
        <PanelButton
          editor={editor}
          label={t.block.moveUp}
          icon={ArrowUp}
          disabled={!s.has || !s.up}
          onClick={act('up')}
        />
        <PanelButton
          editor={editor}
          label={t.block.moveDown}
          icon={ArrowDown}
          disabled={!s.has || !s.down}
          onClick={act('down')}
        />
        <PanelButton
          editor={editor}
          label={t.block.duplicate}
          icon={Copy}
          disabled={!s.has}
          onClick={act('duplicate', onClose)}
        />
        <PanelButton
          editor={editor}
          label={t.block.delete}
          icon={Trash2}
          destructive
          disabled={!s.has}
          onClick={act('delete', onClose)}
        />
      </div>
      {s.turn.length > 0 && (
        <>
          <div className="px-3 pt-2 pb-1 text-xs text-muted-foreground">{t.block.turnInto}</div>
          <div className="grid grid-cols-2 gap-x-1 @md/panel:grid-cols-4">
            {COMMANDS.filter((c) => s.turn.includes(c.id)).map((c) => (
              <PanelButton
                editor={editor}
                editor={editor}
                key={c.id}
                label={labelOf(c)}
                onClick={() => {
                  const block = selectedBlock(editor.state)
                  if (block) turnInto(editor, c, block.pos)
                  onClose()
                }}
              />
            ))}
          </div>
        </>
      )}
    </div>
  )
}
