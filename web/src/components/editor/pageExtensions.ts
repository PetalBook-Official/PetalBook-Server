// The extensions of the page editor: the Markdown layer's own, with what only
// the page needs on top. The Markdown tests and the history view do not get
// these: they have no uploads and no pasting.

import type { Extensions } from '@tiptap/core'
import { Placeholder } from '@tiptap/extensions'
import { createExtensions } from '@/markdown'
import { addressToUrl } from '@/lib/fileAddress'
import { t } from '@/i18n'
import { PlainTextPaste } from './paste'
import { CodeBlockWithView } from './code/codeBlock'
import { PageFiles, type PageFilesOptions } from './pageFiles'
import { TableTools } from './table/TableTools'
import { PageLinks, type PageLinksOptions } from './pageLinks'
import { PageLinkPicker } from './pageLinkPicker'
import { BlockHandle } from './block/BlockHandle'
import { SlashMenuTrigger } from './slash/slashMenu'

export function createPageExtensions(files: PageFilesOptions, links?: PageLinksOptions): Extensions {
  return [
    // A link click edits instead of navigating; images are drawn from the
    // address the page keeps, mapped to where the browser can load it.
    ...createExtensions({
      linkOpensOnClick: false,
      resolveImageSrc: (src) => addressToUrl(files.space, files.getFolder(), src),
      codeBlock: CodeBlockWithView,
    }),
    // Keeps tables writable as Markdown while they are edited (header row, column alignment).
    TableTools,
    PlainTextPaste,
    PageFiles.configure(files),
    ...(links ? [PageLinks.configure(links), PageLinkPicker] : []),
    SlashMenuTrigger,
    BlockHandle,
    // The hints of an empty line (display only): what the page is for, then how to insert something.
    Placeholder.configure({
      placeholder: ({ editor, node, pos }) => {
        if (node.type.name !== 'paragraph') return ''
        // A cell is one line of inline text: no menu of blocks there. Nor what the page is for, though a page
        // that is one new table has no text and counts as empty: the sentence does not fit a cell.
        // (While a change is being applied the position can be of a document the editor does not hold yet: no
        // hint then, and the next look at the page gives it.)
        const doc = editor.state.doc
        if (pos > doc.content.size) return ''
        const inCell = ['tableCell', 'tableHeader'].includes(doc.resolve(pos).parent.type.name)
        if (inCell) return ''
        if (editor.isEmpty) return t.editor.bodyPlaceholder
        return typeof matchMedia === 'function' && matchMedia('(pointer: coarse)').matches
          ? t.slash.placeholderTouch
          : t.slash.placeholder
      },
      showOnlyCurrent: true,
      includeChildren: true,
      emptyNodeClass: 'is-empty pb-placeholder',
    }),
  ]
}
