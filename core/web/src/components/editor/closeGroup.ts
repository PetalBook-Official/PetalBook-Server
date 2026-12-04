import type { Transaction } from '@tiptap/pm/state'
import { closeHistory } from '@tiptap/pm/history'

// A command for a chain: ends the undo group before the change that follows it, so that change is a step of
// Undo of its own and not a part of the typing before it.
export const closeGroup = ({ tr }: { tr: Transaction }) => {
  closeHistory(tr)
  return true
}
