// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { act } from 'react'
import { Route, Routes } from 'react-router'
import { spaceApi } from '@/api/client'
import { keys } from '@/api/hooks'
import { QuickCaptureProvider } from '@/components/layout/QuickCapture'
import { FileOpsProvider } from '@/components/files/FileOps'
import { SidebarProvider } from '@/components/ui/sidebar'
import TagsPage from '@/pages/TagsPage'
import { t } from '@/i18n'
import { byLabel, click, installDomShims, locationText, mount, settle, type, type FxMounted } from '@/testing/harness'

// The page of all tags, and the three dialogs that change a tag. Menus and dialogs are built when they open, so each
// is opened here. jsdom has no layout: the phone and tablet widths are checked by the classes that decide them
// (a row that truncates its name, a 44 px button, a sheet on a phone) and by the width the tests give matchMedia.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
let clock = Date.parse('2026-12-01T10:00:00Z')
afterEach(async () => {
  await m?.unmount()
  m = undefined
  restoreMedia?.()
  restoreMedia = undefined
})

let restoreMedia: (() => void) | undefined
// A phone: the viewport is under 768 px wide, which is what useIsMobile asks matchMedia.
function phone() {
  const real = window.matchMedia
  window.matchMedia = ((query: string) => ({
    matches: /max-width: 767px/.test(query),
    media: query,
    addEventListener() {},
    removeEventListener() {},
    addListener() {},
    removeListener() {},
    dispatchEvent: () => false,
    onchange: null,
  })) as typeof window.matchMedia
  restoreMedia = () => void (window.matchMedia = real)
}

const ui = (
  <SidebarProvider>
    <QuickCaptureProvider>
      <FileOpsProvider>
        <Routes>
          <Route path="/s/:space/tags" element={<TagsPage />} />
        </Routes>
      </FileOpsProvider>
    </QuickCaptureProvider>
  </SidebarProvider>
)

// Each page made at its own minute, so "recent" has an order.
const make = async (title: string, tags: string[]) => {
  clock += 60_000
  await spaceApi('default').createPage({ meta: { title, tags } })
}

async function scene(options: { readOnly?: boolean } = {}) {
  clock = Date.parse('2026-12-01T10:00:00Z')
  m = await mount(ui, {
    entries: ['/s/default/tags'],
    fixtures: {
      mode: 'single',
      empty: true,
      now: () => clock,
      data: options.readOnly
        ? (d) => {
            d.spaces[0].info.permissions = ['read']
            d.spaces[0].info.role = 'viewer'
          }
        : undefined,
    },
  })
  await make('一', ['yellow', 'apple'])
  await make('二', ['yellow'])
  await make('三', ['yellow', 'cherry'])
  await make('四', ['cherry', 'banana'])
  await make('五', ['apple'])
  await act(async () => {
    await m!.qc.invalidateQueries({ queryKey: keys.tags('default') })
  })
  await settle(() => rows().length === 4, 'the tags')
}

// A target 44 px tall (or wide, or at least so) on a touch screen and on any screen under 1024 px wide, and nothing
// that takes it back above some width: a mouse on a desktop keeps the compact size.
function touch44(el: Element | null | undefined, prop: 'h' | 'min-h' | 'min-w' = 'h') {
  const cls = el?.getAttribute('class') ?? ''
  expect(cls).toContain(`max-lg:${prop}-11`)
  expect(cls).toContain(`pointer-coarse:${prop}-11`)
  expect(cls).not.toMatch(new RegExp(`(^|\\s)(sm|md|lg):${prop}-`))
}

const list = () => document.querySelector<HTMLElement>(`ul[aria-label="${t.tags.title}"]`)
const rows = () => [...(list()?.querySelectorAll<HTMLElement>('li[data-tag]') ?? [])]
const names = () => rows().map((r) => r.getAttribute('data-tag'))
const dialog = () => document.querySelector<HTMLElement>('[role="dialog"]')
const menuItem = (text: string) =>
  [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find((i) => i.textContent === text)
const button = (text: string) =>
  [...document.querySelectorAll<HTMLButtonElement>('[role="dialog"] button')].find((b) => b.textContent === text)
const posts = () => m!.requests.filter((r) => r.method === 'POST' && r.url.endsWith('/tags/rename'))
const deletes = () => m!.requests.filter((r) => r.method === 'DELETE' && r.url.includes('/tags?'))
const openMenu = async (tag: string) => {
  await click(byLabel(t.tags.more(tag)))
  await settle(() => menuItem(t.tags.rename) !== undefined, 'the menu')
}

describe('the page of all tags', () => {
  it('lists every tag with its count and time, one line each, with a 44 px menu button', async () => {
    await scene()
    // By count, then name.
    expect(names()).toEqual(['yellow', 'apple', 'cherry', 'banana'])
    const yellow = rows()[0]
    expect(yellow.textContent).toContain(t.tags.pages(3))
    expect(yellow.textContent).toContain(t.tags.updated('').trim())
    // A phone and a tablet: the line is one flex row that never grows past the screen, the name truncates, the
    // count keeps its place at the right and the button is 44 px.
    for (const row of rows()) {
      expect(row.className).toMatch(/\bflex\b/)
      expect(row.className).toMatch(/\bmin-w-0\b/)
      expect(row.querySelector('a span.truncate')).not.toBeNull()
      expect(row.querySelector('a')!.className).toMatch(/\bmax-w-full\b/)
      // The name is a small pill; the link around it is the 44 px target.
      touch44(row.querySelector('a'), 'min-h')
      touch44(row.querySelector('a'), 'min-w')
      expect(row.querySelector('.tabular-nums')!.className).toMatch(/\bshrink-0\b/)
      expect(row.querySelector('button')!.className).toMatch(/\bsize-11\b/)
    }
    const column = document.querySelector<HTMLElement>('.max-w-\\[760px\\]')!
    expect(column.className).toMatch(/\bmin-w-0\b/)
    expect(list()!.className).not.toMatch(/overflow-x/)
    touch44(document.querySelector('input[type="search"]'))
    for (const radio of document.querySelectorAll('[role="radio"]')) touch44(radio, 'min-h')
  })

  it('searches by a part of the name, in any case, and says when nothing matches', async () => {
    await scene()
    await type(document.querySelector<HTMLInputElement>(`input[aria-label="${t.tags.search}"]`)!, 'AN')
    await settle(() => names().length === 1, 'filtered')
    expect(names()).toEqual(['banana'])
    await type(document.querySelector<HTMLInputElement>(`input[aria-label="${t.tags.search}"]`)!, '没有这个')
    await settle(() => list()!.textContent!.includes(t.tags.noMatch), 'nothing matches')
  })

  it('sorts by count, name or recent use, kept in the address', async () => {
    await scene()
    const radio = (s: string) => document.querySelector<HTMLElement>(`[role="radio"]`) && byText(s)
    const byText = (s: string) =>
      [...document.querySelectorAll<HTMLElement>('[role="radio"]')].find((e) => e.textContent === s)
    await click(radio(t.tags.sort.name))
    await settle(() => locationText().endsWith('?sort=name'), 'the address says it')
    expect(names()).toEqual(['apple', 'banana', 'cherry', 'yellow'])
    await click(radio(t.tags.sort.recent))
    await settle(() => locationText().endsWith('?sort=recent'), 'recent')
    // 五 (apple) is the newest page, then 四 (banana and cherry, by name), then 三 (yellow).
    expect(names()).toEqual(['apple', 'banana', 'cherry', 'yellow'])
    await click(radio(t.tags.sort.count))
    await settle(() => !locationText().includes('sort='), 'back to the default')
    expect(names()).toEqual(['yellow', 'apple', 'cherry', 'banana'])
    expect(byText(t.tags.sort.count)!.getAttribute('aria-checked')).toBe('true')
  })

  it('draws 200 at a time and offers the rest', async () => {
    await scene()
    for (let i = 0; i < 205; i++)
      await spaceApi('default').createPage({ meta: { title: `多${i}`, tags: [`t${String(i).padStart(3, '0')}`] } })
    await act(async () => {
      await m!.qc.invalidateQueries({ queryKey: keys.tags('default') })
    })
    await settle(() => rows().length === 200, '200 rows')
    const more = [...document.querySelectorAll<HTMLButtonElement>('button')].find(
      (b) => b.textContent === t.tags.showMore(9),
    )!
    touch44(more)
    await click(more)
    await settle(() => rows().length === 209, 'all of them')
  })

  it('without the write permission there is no menu to change a tag', async () => {
    await scene({ readOnly: true })
    expect(byLabel(t.tags.more('yellow'))).toBeNull()
    expect(rows()).toHaveLength(4)
  })
})

describe('renaming', () => {
  it('asks for a new name, sends it with the count that was shown, and the page follows', async () => {
    await scene()
    await openMenu('yellow')
    await click(menuItem(t.tags.rename))
    await settle(() => document.getElementById('tag-rename-name') !== null, 'the dialog')
    // How many pages the rename rewrites is said before it is sent, as for a merge or a delete.
    expect(dialog()!.textContent).toContain(t.tags.renameSummary(3))
    // The same name, or none, is said at once and sends nothing.
    await click(button(t.tags.renameConfirm))
    expect(dialog()!.textContent).toContain(t.tags.sameName)
    await type(document.getElementById('tag-rename-name') as HTMLInputElement, '  ')
    await click(button(t.tags.renameConfirm))
    expect(dialog()!.textContent).toContain(t.tags.blankName)
    expect(posts()).toHaveLength(0)
    await type(document.getElementById('tag-rename-name') as HTMLInputElement, 'lemon')
    await click(button(t.tags.renameConfirm))
    await settle(() => posts().length === 1, 'the request')
    expect(JSON.parse(posts()[0].body!)).toEqual({ from: 'yellow', to: 'lemon', pages: 3, merge: false })
    await settle(() => dialog() === null && names().includes('lemon'), 'renamed')
    expect(names()).not.toContain('yellow')
  })

  it('a name that exists turns into the merge confirmation for it, with what changes', async () => {
    await scene()
    await spaceApi('default').setTagColor('apple', 'blue')
    await act(async () => {
      await m!.qc.invalidateQueries({ queryKey: keys.tags('default') })
    })
    await openMenu('yellow')
    await click(menuItem(t.tags.rename))
    await settle(() => document.getElementById('tag-rename-name') !== null, 'the dialog')
    await type(document.getElementById('tag-rename-name') as HTMLInputElement, 'apple')
    await click(button(t.tags.renameConfirm))
    // The refusal is the question: the dialog says what merging would do.
    await settle(
      () => dialog()?.textContent?.includes(t.tags.mergeSummary('yellow', 'apple', 3)) === true,
      'the merge question',
    )
    expect(dialog()!.textContent).toContain(t.tags.keepsColour('apple'))
    expect(posts()).toHaveLength(1)
    await click(button(t.tags.mergeConfirm))
    await settle(() => posts().length === 2, 'the merge request')
    expect(JSON.parse(posts()[1].body!)).toEqual({ from: 'yellow', to: 'apple', pages: 3, merge: true })
    await settle(() => dialog() === null && !names().includes('yellow'), 'merged')
    expect(rows().find((r) => r.getAttribute('data-tag') === 'apple')!.textContent).toContain(t.tags.pages(4))
  })

  it('a count that changed meanwhile is told, and asked again with the new one', async () => {
    await scene()
    await openMenu('yellow')
    await click(menuItem(t.tags.rename))
    await settle(() => document.getElementById('tag-rename-name') !== null, 'the dialog')
    // Somebody tags another page while the dialog is open.
    await spaceApi('default').createPage({ meta: { title: '又一', tags: ['yellow'] } })
    await type(document.getElementById('tag-rename-name') as HTMLInputElement, 'lemon')
    await click(button(t.tags.renameConfirm))
    await settle(() => dialog()?.textContent?.includes(t.tags.changed(4)) === true, 'the new number')
    expect(dialog()!.textContent).toContain(t.tags.renameSummary(4))
    expect(JSON.parse(posts()[0].body!).pages).toBe(3)
    // Nothing was renamed, and the same dialog is still there to confirm.
    expect(names()).toContain('yellow')
    await click(button(t.tags.renameConfirm))
    await settle(() => posts().length === 2, 'asked again')
    expect(JSON.parse(posts()[1].body!)).toEqual({ from: 'yellow', to: 'lemon', pages: 4, merge: false })
    await settle(() => dialog() === null, 'done')
  })
})

describe('merging', () => {
  it('picks the tag from a searchable list, says what changes, and merges', async () => {
    await scene()
    await spaceApi('default').setTagColor('yellow', 'red')
    const rev = (await spaceApi('default').views({ tag: 'yellow' })).rev
    await spaceApi('default').putViews(
      { tag: 'yellow' },
      { baseRev: rev, views: [{ name: '黄色视图', layout: 'list' }] },
    )
    await act(async () => {
      await m!.qc.invalidateQueries({ queryKey: keys.tags('default') })
    })
    await settle(() => rows().length === 4, 'tags again')
    await openMenu('yellow')
    await click(menuItem(t.tags.merge))
    await settle(
      () => document.querySelector('input[type="search"][aria-label="' + t.tags.mergeSearch + '"]') !== null,
      'the list',
    )
    // Every other tag, found by typing; the buttons are 44 px.
    const pick = () => [...dialog()!.querySelectorAll<HTMLElement>('li button')]
    expect(pick().map((b) => b.textContent)).toHaveLength(3)
    expect(pick().every((b) => /min-h-11/.test(b.className))).toBe(true)
    await type(
      document.querySelector<HTMLInputElement>('input[type="search"][aria-label="' + t.tags.mergeSearch + '"]')!,
      'ban',
    )
    await settle(() => pick().length === 1, 'filtered')
    await click(pick()[0])
    await settle(
      () => dialog()?.textContent?.includes(t.tags.mergeSummary('yellow', 'banana', 3)) === true,
      'confirmation',
    )
    // banana has no colour, so it takes yellow's, and the saved view moves.
    expect(dialog()!.textContent).toContain(t.tags.takesColour('banana'))
    expect(dialog()!.textContent).toContain(t.tags.viewsMove(1))
    await click(button(t.tags.mergeConfirm))
    await settle(() => posts().length === 1, 'the request')
    expect(JSON.parse(posts()[0].body!)).toEqual({ from: 'yellow', to: 'banana', pages: 3, merge: true })
    await settle(() => dialog() === null, 'closed')
  })

  it('the saved views of two tags that do not fit are refused with a sentence, and nothing changes', async () => {
    await scene()
    m!.fx.fail('POST', '/api/spaces/:space/tags/rename', 409, { code: 'views_full' })
    await openMenu('yellow')
    await click(menuItem(t.tags.merge))
    await settle(() => dialog()?.querySelector('li button') != null, 'the list')
    await click(dialog()!.querySelector('li button'))
    await settle(() => button(t.tags.mergeConfirm) !== undefined, 'confirmation')
    await click(button(t.tags.mergeConfirm))
    await settle(() => dialog()?.textContent?.includes(t.tags.viewsFull) === true, 'the sentence')
    expect(names()).toContain('yellow')
  })

  it('is a sheet on a phone, with buttons of 44 px', async () => {
    phone()
    await scene()
    await openMenu('yellow')
    await click(menuItem(t.tags.merge))
    await settle(() => document.querySelector('[data-slot="sheet-content"]') !== null, 'the sheet')
    const footer = document.querySelector('[data-slot="dialog-footer"]')!
    for (const b of footer.querySelectorAll('button')) touch44(b)
    touch44(dialog()!.querySelector('input'))
  })

  it('has buttons and a name box of 44 px on a touch screen or a tablet', async () => {
    await scene()
    await openMenu('yellow')
    await click(menuItem(t.tags.rename))
    await settle(() => document.getElementById('tag-rename-name') !== null, 'the dialog')
    touch44(document.getElementById('tag-rename-name'))
    const footer = document.querySelector('[data-slot="dialog-footer"]')!
    expect(footer.querySelectorAll('button')).toHaveLength(2)
    for (const b of footer.querySelectorAll('button')) touch44(b)
  })
})

describe('deleting', () => {
  it('says how many pages lose the tag and what goes with it, and sends the count', async () => {
    await scene()
    await spaceApi('default').setTagColor('yellow', 'red')
    const rev = (await spaceApi('default').views({ tag: 'yellow' })).rev
    await spaceApi('default').putViews(
      { tag: 'yellow' },
      {
        baseRev: rev,
        views: [
          { name: 'a', layout: 'list' },
          { name: 'b', layout: 'list' },
        ],
      },
    )
    await act(async () => {
      await m!.qc.invalidateQueries({ queryKey: keys.tags('default') })
    })
    await settle(() => byLabel(t.tags.more('yellow')) !== null, 'tags again')
    await openMenu('yellow')
    await click(menuItem(t.tags.delete))
    await settle(() => dialog()?.textContent?.includes(t.tags.deleteSummary('yellow', 3)) === true, 'the confirmation')
    await settle(() => dialog()!.textContent!.includes(t.tags.deleteExtras(true, 2)), 'what goes with it')
    await click(button(t.tags.deleteConfirm))
    await settle(() => deletes().length === 1, 'the request')
    expect(deletes()[0].url).toBe(`/api/spaces/default/tags?tag=yellow&pages=3`)
    await settle(() => dialog() === null && !names().includes('yellow'), 'deleted')
    expect(names()).toEqual(['apple', 'cherry', 'banana'])
  })

  it('asks again when the count changed, and says when a tag is too large to change', async () => {
    await scene()
    await openMenu('apple')
    await click(menuItem(t.tags.delete))
    await settle(() => button(t.tags.deleteConfirm) !== undefined, 'the dialog')
    await spaceApi('default').createPage({ meta: { title: '又一', tags: ['apple'] } })
    await click(button(t.tags.deleteConfirm))
    await settle(() => dialog()?.textContent?.includes(t.tags.changed(3)) === true, 'the new number')
    expect(dialog()!.textContent).toContain(t.tags.deleteSummary('apple', 3))
    m!.fx.fail('DELETE', '/api/spaces/:space/tags', 409, { code: 'too_large', current: { pages: 3, max: 2 } })
    await click(button(t.tags.deleteConfirm))
    await settle(() => dialog()?.textContent?.includes(t.tags.tooLarge(3, 2)) === true, 'too large')
  })
})
