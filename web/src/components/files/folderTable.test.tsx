// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { Route, Routes } from 'react-router'
import type { FixtureServer } from '@/api/fixtures/server'
import { FolderList, RecentList, TagList } from '@/pages/Lists'
import { FileOpsProvider } from '@/components/files/FileOps'
import { QuickCaptureProvider } from '@/components/layout/QuickCapture'
import { SidebarProvider } from '@/components/ui/sidebar'
import { t } from '@/i18n'
import { tc } from '@/i18n/console'
import { act } from 'react'
import { byLabel, click, installDomShims, mount, settle, type FxMounted } from '@/testing/harness'
import { browserPrefs, prefsStore, setPrefsStore, type PrefsStore } from '@/lib/prefsStore'
import { readPrefs } from '@/lib/tablePrefs'
import { forgetViewAs, startViewAs } from '@/lib/viewAs'
import { setTextMeasure } from '@/lib/textWidth'

// The folder as a table: subfolders first or mixed in, a column for each thing a page has, sort by a header, the filters
// above it as chips, a star that fades in, a phone's rows, and where the person's choices are kept.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())
let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
  setPrefsStore(browserPrefs)
})

const shell = (
  <SidebarProvider>
    <QuickCaptureProvider>
      <Routes>
        <Route
          path="/s/:space/f/*"
          element={
            <FileOpsProvider>
              <FolderList />
            </FileOpsProvider>
          }
        />
        <Route
          path="/s/:space/recent"
          element={
            <FileOpsProvider>
              <RecentList />
            </FileOpsProvider>
          }
        />
        <Route
          path="/s/:space/t/*"
          element={
            <FileOpsProvider>
              <TagList />
            </FileOpsProvider>
          }
        />
      </Routes>
    </QuickCaptureProvider>
  </SidebarProvider>
)
const send = (fx: FixtureServer, method: string, path: string, body?: unknown) => fx.on()(method, path, body)

function seed(server: FixtureServer) {
  send(server, 'POST', '/folders', { path: 'Notes' })
  send(server, 'POST', '/folders', { path: 'Notes/Sub' })
  const make = (title: string, meta: Record<string, unknown>) =>
    send(server, 'POST', '/pages', { folder: 'Notes', meta: { title, ...meta }, body: `${title} 正文\n` })
  make('Bravo', { source: ['书', '电影'], tags: ['x'], subtitle: '副' })
  make('Alpha', { source: '音乐', created: '2026-01-05' })
  make('Charlie', { tags: ['y'], icon: 'flower', color: 'pink' })
}
const open = async (entries = '/s/default/f/Notes') => {
  m = await mount(shell, { fixtures: true, entries: (server) => (seed(server), [entries]) })
  await settle(() => document.querySelectorAll('tr[data-row]').length === 4, 'the rows')
}
const rowKeys = () => [...document.querySelectorAll('tr[data-row]')].map((r) => r.getAttribute('data-row'))
const headers = () => [...document.querySelectorAll('thead th')].map((h) => h.getAttribute('data-column'))
const calls = () =>
  m!.requests
    .filter((r) => r.method === 'GET' && /\/pages\?/.test(r.url))
    .map((r) => new URL(r.url, 'http://x').searchParams)

describe('the folder as a table', () => {
  it('has a row for the subfolder and each page, subfolders first, with the columns of a page', async () => {
    await open()
    expect(rowKeys()[0]).toBe('f:Notes/Sub')
    expect(rowKeys().slice(1)).toHaveLength(3)
    expect(headers()).toEqual(expect.arrayContaining(['title', 'updated', 'tags', 'source', 'created', 'subtitle']))
    const bravo =
      document.querySelector('tr[data-row^="p:"]:has([title])') ?? document.querySelector('tr[data-row^="p:"]')!
    expect(document.body.textContent).toContain('Bravo')
    expect(document.body.textContent).toContain('电影')
    expect(bravo).not.toBeNull()
    // The excerpt is a muted line under the bold title; a folder says how many pages it holds.
    expect(document.querySelector('tr[data-row="f:Notes/Sub"]')!.textContent).toContain(t.ftable.pages(0))
    // A page with an icon of its own shows it.
    expect(document.querySelector('svg[data-icon="flower"]')).not.toBeNull()
  })

  it("shows a folder's Updated, the newest page below it, and nothing for an empty folder", async () => {
    m = await mount(shell, {
      fixtures: true,
      entries: (server) => {
        send(server, 'POST', '/folders', { path: 'Notes/Empty' })
        send(server, 'POST', '/pages', { folder: 'Notes/Deep/Er', meta: { title: 'Down' }, body: 'x\n' })
        return ['/s/default/f/Notes']
      },
    })
    await settle(() => document.querySelectorAll('tr[data-row]').length === 2, 'the rows')
    const cell = (key: string) =>
      document.querySelector(`tr[data-row="${key}"] td[data-column="updated"]`) ??
      document.querySelectorAll(`tr[data-row="${key}"] td`)[1]
    const deep = document.querySelector('tr[data-row="f:Notes/Deep"] time')
    expect(deep).not.toBeNull()
    expect(deep!.textContent).toBe(t.time.justNow)
    expect(document.querySelector('tr[data-row="f:Notes/Empty"] time')).toBeNull()
    expect(cell('f:Notes/Empty')).not.toBeNull()
  })

  it('sorts by a header, and by the source, and says so in the address of the listing', async () => {
    await open()
    const header = (name: string) =>
      [...document.querySelectorAll('button')].find((b) => b.getAttribute('aria-label') === tc.table.sortBy(name))
    await click(header(t.ftable.columns.source))
    await settle(() => calls().some((q) => q.get('sort') === 'prop:source'), 'sorted by source')
    await click(header(t.ftable.columns.title))
    await settle(() => calls().some((q) => q.get('sort') === 'title'), 'sorted by title')
  })

  it('mixes the folders in among the pages by name when asked, and remembers that', async () => {
    await open()
    await click(document.querySelector('[data-slot="folders-toggle"]'))
    await settle(
      () => document.querySelector('[data-slot="folders-toggle"]')!.textContent === t.ftable.foldersMixed,
      'mixed',
    )
    expect(JSON.parse(localStorage.getItem('pb.files.mixed')!)).toBe(true)
  })

  it('filters by a source and by a tag behind the filter button, as chips that can be taken away', async () => {
    await open()
    await click(document.querySelector('[data-slot="filter-button"]'))
    await settle(() => document.querySelector('[role="dialog"], [data-slot="popover-content"]') !== null, 'the popover')
    const pill = (text: string) =>
      [...document.querySelectorAll('button[aria-pressed]')].find((b) => b.textContent === text) as HTMLElement
    await settle(() => !!pill('书'), 'the used sources')
    await click(pill('书'))
    await settle(() => calls().some((q) => (q.get('filter') ?? '').includes('"source"')), 'filtered by source')
    await settle(() => document.querySelectorAll('tr[data-row]').length === 1, 'one page is left')
    expect(document.querySelector('tr[data-row]')!.textContent).toContain('Bravo')
    const chip = document.querySelector('[data-slot="filter-chip"]')!
    expect(chip.textContent).toContain('书')
    // The folders are not listed while the pages are filtered; taking the chip away brings everything back.
    await click(chip.querySelector('button'))
    await settle(() => document.querySelectorAll('tr[data-row]').length === 4, 'everything again')
    expect(document.querySelector('[data-slot="filter-chip"]')).toBeNull()
  })

  it('has a star at the end of a row that fades in over 150 ms, always on a touch screen, and keeps a favourite lit', async () => {
    await open()
    const star = document.querySelector<HTMLElement>('tr[data-row^="p:"] [data-slot="row-star"]')!
    expect(star.className).toMatch(/opacity-0/)
    expect(star.className).toMatch(/duration-150/)
    expect(star.className).toMatch(/transition-opacity/)
    expect(star.className).toMatch(/group-hover\/row:opacity-100/)
    expect(star.className).toMatch(/pointer-coarse:opacity-40/)
    await click(star)
    await settle(
      () => document.querySelector('tr[data-row^="p:"] [data-slot="row-star"][aria-pressed="true"]') !== null,
      'favourited',
    )
    expect(document.querySelector('[data-slot="row-star"][aria-pressed="true"]')!.className).not.toMatch(
      /\bopacity-0\b/,
    )
  })

  it('keeps the columns, their order and widths in the preferences store, never a server', async () => {
    const kept: Record<string, unknown> = {}
    const store: PrefsStore = {
      read: (k) => kept[k] ?? null,
      write: (k, v) => void (kept[k] = v),
      remove: (k) => void delete kept[k],
    }
    setPrefsStore(store)
    await open()
    await click(document.querySelector('[data-slot="table-settings"]'))
    await settle(
      () =>
        document.querySelector(
          'input[type="checkbox"][aria-label], [role="dialog"] input[type="checkbox"], [data-slot="popover-content"] input[type="checkbox"]',
        ) !== null,
      'the settings',
    )
    const box = [...document.querySelectorAll<HTMLInputElement>('input[type="checkbox"]')].find(
      (i) => i.closest('label')?.textContent === t.ftable.columns.subtitle,
    )!
    await click(box)
    await settle(() => !headers().includes('subtitle'), 'the subtitle column is gone')
    expect(readPrefs('files:Notes')).toMatchObject({ hidden: ['subtitle'], custom: true })
    expect(prefsStore()).toBe(store)
    expect(Object.keys(kept)).toEqual(['pb.table.files:Notes'])
    expect(localStorage.length).toBe(0)
    expect(m!.requests.some((r) => r.method !== 'GET' && /prefs/.test(r.url))).toBe(false)
  })
})

describe('on a phone', () => {
  const phone = () => {
    const real = window.matchMedia
    window.matchMedia = ((query: string) => ({
      matches: /max-width/.test(query),
      media: query,
      addEventListener() {},
      removeEventListener() {},
      addListener() {},
      removeListener() {},
      dispatchEvent: () => false,
      onchange: null,
    })) as typeof window.matchMedia
    return () => void (window.matchMedia = real)
  }

  it('is the same row in Recent and in a tag, and names the folder there, but not inside a folder', async () => {
    const restore = phone()
    try {
      m = await mount(shell, { fixtures: true, entries: (server) => (seed(server), ['/s/default/recent']) })
      await settle(() => document.querySelectorAll('[data-slot="phone-rows"] > li').length >= 3, 'the rows')
      const bravo = [...document.querySelectorAll('[data-slot="phone-rows"] > li')].find((r) =>
        r.textContent?.includes('Bravo'),
      )!
      expect(bravo.querySelector('[data-slot="row-folder"]')!.textContent).toBe('Notes')
      expect(bravo.querySelector('time')).not.toBeNull()
      expect(bravo.querySelectorAll('button')).toHaveLength(1)
      expect(bravo.className).not.toMatch(/rounded|border/)
      await m.unmount()
      m = await mount(shell, { fixtures: true, entries: (server) => (seed(server), ['/s/default/t/x']) })
      await settle(() => document.querySelectorAll('[data-slot="phone-rows"] > li').length === 1, 'the tag list')
      expect(document.querySelector('[data-slot="row-folder"]')!.textContent).toBe('Notes')
      await m.unmount()
      m = await mount(shell, { fixtures: true, entries: (server) => (seed(server), ['/s/default/f/Notes']) })
      await settle(() => document.querySelectorAll('[data-slot="phone-rows"] > li').length === 4, 'the folder')
      expect(document.querySelector('[data-slot="row-folder"]')).toBeNull()
    } finally {
      restore()
    }
  })

  // Widths as a browser would give them, read from the list's one probe row: every character of a text 6px (what a
  // canvas measures), a tag or a source 34px more than its text, "+0" 20px and each more digit 7, a star 24, and the
  // meta line `line` px beside it (jsdom has no CSS: the gaps are 0). What is read inside the rows is noted: nothing
  // should be.
  const widths = (initial = 66) => {
    let line = initial
    const real = Element.prototype.getBoundingClientRect
    const read: string[] = []
    Element.prototype.getBoundingClientRect = function (this: Element) {
      if (this.closest('[data-slot="phone-rows"]')) read.push(this.outerHTML.slice(0, 80))
      const i = this.parentElement?.matches('[data-probe="chips"]')
        ? [...this.parentElement.children].indexOf(this)
        : -1
      const w = this.matches('[data-probe="meta"]')
        ? line
        : this.matches('[data-probe="star"]')
          ? 24
          : this.matches('[data-probe="folder"]')
            ? 28
            : i === 0 || i === 2
              ? 46
              : i === 1
                ? 44
                : i === 3
                  ? 20
                  : i === 4
                    ? 27
                    : 0
      return { width: w, height: 16, top: 0, left: 0, right: w, bottom: 16, x: 0, y: 0, toJSON: () => ({}) } as DOMRect
    }
    setTextMeasure((text) => [...text].length * 6)
    return Object.assign(
      () => {
        Element.prototype.getBoundingClientRect = real
        setTextMeasure(undefined)
      },
      { read, setLine: (n: number) => void (line = n) },
    )
  }
  const rowOf = (name: string) =>
    [...document.querySelectorAll<HTMLElement>('[data-slot="phone-rows"] > li')].find((r) =>
      r.textContent?.includes(name),
    )!
  const shownChips = (row: Element) =>
    [...row.querySelector('[data-slot="row-chips-shown"]')!.children].filter(
      (c) => !c.matches('[data-slot="row-more"]'),
    )

  it('shows the chips that fit at their natural widths and counts the rest in "+n"', async () => {
    const restore = phone()
    const unmeasure = widths()
    try {
      m = await mount(shell, { fixtures: true, entries: (server) => (seed(server), ['/s/default/f/Notes']) })
      await settle(() => document.querySelector('[data-slot="phone-rows"]') !== null, 'the rows')
      const bravo = rowOf('Bravo')
      // Chips of 40 (x), 40 (书) and 46 (电影) in 66: one and "+2" (40 + 20); two would need 100.
      await settle(() => bravo.querySelector('[data-slot="row-more"]')?.textContent === '+2', 'the "+2"')
      const shown = shownChips(bravo)
      expect(shown.map((c) => c.textContent)).toEqual(['x'])
      expect(shown[0].className).toMatch(/\bshrink-0\b/)
      // No copies are drawn to be measured, and no row's layout was read: only the list's probe.
      expect(document.querySelector('[data-slot="chip-measure"]')).toBeNull()
      expect(unmeasure.read).toEqual([])
    } finally {
      unmeasure()
      restore()
    }
  })

  it('shows only "+n" when there is no room for even a capped chip, and nothing for a row without chips', async () => {
    const restore = phone()
    // A meta line of 30: after "+3" (20) there are 10 left, less than a capped chip's 34 + "M…".
    const unmeasure = widths(30)
    try {
      m = await mount(shell, { fixtures: true, entries: (server) => (seed(server), ['/s/default/f/Notes']) })
      await settle(() => document.querySelector('[data-slot="row-more"]') !== null, 'the "+n"')
      const bravo = rowOf('Bravo')
      expect(bravo.querySelector('[data-slot="row-more"]')!.textContent).toBe('+3')
      expect(shownChips(bravo)).toEqual([])
      expect(bravo.querySelector('[data-slot="row-chips-text"]')!.textContent).toBe(
        t.list.rowChips('x', t.fmt.list(['书', '电影'])),
      )
      // A folder has no chips: no "+n", no pill.
      expect(rowOf('Sub').querySelector('[data-slot="row-chips"]')).toBeNull()
    } finally {
      unmeasure()
      restore()
    }
  })

  it('draws a row again only when what it shows changes, not when the width moves no "+n"', async () => {
    const restore = phone()
    const unmeasure = widths(66)
    const observers: { cb: ResizeObserverCallback; els: Element[] }[] = []
    const RealRO = window.ResizeObserver
    window.ResizeObserver = class {
      rec: { cb: ResizeObserverCallback; els: Element[] }
      constructor(cb: ResizeObserverCallback) {
        this.rec = { cb, els: [] }
        observers.push(this.rec)
      }
      observe(el: Element) {
        this.rec.els.push(el)
      }
      unobserve() {}
      disconnect() {}
    } as unknown as typeof ResizeObserver
    let width = 300
    const realWidth = Object.getOwnPropertyDescriptor(Element.prototype, 'clientWidth')!
    Object.defineProperty(Element.prototype, 'clientWidth', { configurable: true, get: () => width })
    try {
      m = await mount(shell, { fixtures: true, entries: (server) => (seed(server), ['/s/default/f/Notes']) })
      await settle(() => rowOf('Bravo')?.querySelector('[data-slot="row-more"]')?.textContent === '+2', 'the "+2"')
      const list = observers.find((o) => o.els.some((e) => e.matches('[data-slot="narrow-list"]')))!
      // One observer, on the list: no row is observed.
      expect(list.els).toHaveLength(1)
      expect(observers.flatMap((o) => o.els).filter((e) => e.closest('[data-slot="phone-rows"]'))).toEqual([])
      const resize = async (line: number) => {
        unmeasure.setLine(line)
        width += 10
        await act(async () => list.cb([], {} as ResizeObserver))
      }
      // A meta line says what its chips are each time it is drawn: the count is how many were drawn.
      const drawn = vi.spyOn(t.list, 'rowChips')
      // 66 → 70: Bravo still shows one chip and "+2"; nothing is drawn.
      await resize(70)
      expect(drawn).toHaveBeenCalledTimes(0)
      // 70 → 100: Bravo shows two and "+1"; its meta line alone is drawn again (Alpha's one source and Charlie's one tag
      // fit at any of these widths).
      await resize(100)
      expect(rowOf('Bravo').querySelector('[data-slot="row-more"]')!.textContent).toBe('+1')
      expect(drawn).toHaveBeenCalledTimes(1)
      drawn.mockRestore()
    } finally {
      Object.defineProperty(Element.prototype, 'clientWidth', realWidth)
      window.ResizeObserver = RealRO
      unmeasure()
      restore()
    }
  })

  it('shows a star before the menu button on the row of a favourite, and only there', async () => {
    const restore = phone()
    try {
      m = await mount(shell, {
        fixtures: true,
        entries: (server) => {
          seed(server)
          return ['/s/default/f/Notes']
        },
      })
      await settle(() => document.querySelector('[data-slot="phone-rows"]') !== null, 'the rows')
      expect(document.querySelector('[data-slot="favourite-mark"]')).toBeNull()
      const bravo = [...document.querySelectorAll('[data-slot="phone-rows"] > li')].find((r) =>
        r.textContent?.includes('Bravo'),
      )!
      const id = bravo.getAttribute('data-file-key')!.slice(2)
      m.fx.on()('POST', '/favorites', { kind: 'page', target: id })
      await m.qc.invalidateQueries()
      await settle(() => document.querySelectorAll('[data-slot="favourite-mark"]').length === 1, 'the star')
      const mark = document.querySelector('[data-slot="favourite-mark"]')!
      expect(bravo.contains(mark)).toBe(true)
      expect(mark.nextElementSibling!.getAttribute('aria-label')).toContain(t.manage.more)
      expect(mark.getAttribute('aria-label')).toBe(t.fav.add)
    } finally {
      restore()
    }
  })

  it('gives a screen reader every tag and source of a row, not the "+n" of the ones that do not fit', async () => {
    const restore = phone()
    const unmeasure = widths()
    try {
      m = await mount(shell, { fixtures: true, entries: (server) => (seed(server), ['/s/default/f/Notes']) })
      await settle(() => document.querySelector('[data-slot="row-more"]') !== null, 'the "+n"')
      const bravo = [...document.querySelectorAll('[data-slot="phone-rows"] > li')].find((r) =>
        r.textContent?.includes('Bravo'),
      )!
      // What is read out: the text of the row's link outside anything hidden from assistive technology.
      const walker = document.createTreeWalker(bravo.querySelector('a')!, NodeFilter.SHOW_TEXT)
      let spoken = ''
      for (let n = walker.nextNode(); n; n = walker.nextNode()) {
        if (!n.parentElement!.closest('[aria-hidden="true"]')) spoken += n.textContent + ' '
      }
      expect(spoken).toContain(t.list.rowChips('x', t.fmt.list(['书', '电影'])))
      expect(spoken).not.toContain('+2')
      expect(bravo.querySelector('[data-slot="row-more"]')!.closest('[aria-hidden="true"]')).not.toBeNull()
    } finally {
      unmeasure()
      restore()
    }
  })

  // One rule for every row of a list, wide or narrow: a ctrl/⌘-click selects (with `write`), and a new tab is the middle
  // click's or the menu's "Open in new tab", which every row has.
  it('selects on a ctrl-click, and opens a page or a folder in a new tab from its menu', async () => {
    const restore = phone()
    const opened: unknown[][] = []
    const realOpen = window.open
    window.open = ((...a: unknown[]) => (opened.push(a), null)) as typeof window.open
    try {
      m = await mount(shell, { fixtures: true, entries: (server) => (seed(server), ['/s/default/f/Notes']) })
      await settle(() => document.querySelectorAll('[data-slot="phone-rows"] > li').length === 4, 'the rows')
      const row = (name: string) =>
        [...document.querySelectorAll<HTMLElement>('[data-slot="phone-rows"] > li')].find((r) =>
          r.textContent?.includes(name),
        )!
      const items = () => [...document.querySelectorAll('[role="menuitem"]')]
      for (const name of ['Bravo', 'Sub']) {
        const href = row(name).querySelector('a')!.getAttribute('href')
        await act(async () => byLabel(`${t.manage.more}: ${name}`)!.click())
        await settle(() => items().length > 0, `the menu of ${name}`)
        expect(items().map((i) => i.textContent)).toContain(t.manage.openNewTab)
        await click(items().find((i) => i.textContent === t.manage.openNewTab))
        expect(opened.at(-1)).toEqual([href, '_blank', 'noopener'])
        await settle(() => items().length === 0, 'the menu closed')
      }
      const link = row('Charlie').querySelector('a')!
      await act(async () => {
        link.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true, ctrlKey: true }))
      })
      await settle(() => row('Charlie').querySelector('[data-slot="row-check"]') !== null, 'the selection')
      expect(row('Charlie').querySelector('[data-slot="row-check"]')!.getAttribute('aria-checked')).toBe('true')
      expect(opened).toHaveLength(2)
    } finally {
      window.open = realOpen
      restore()
    }
  })

  it('asks for no favourites in a view as someone, whose favourites they are not', async () => {
    const restore = phone()
    sessionStorage.setItem('petalbook.viewAs', 'va_row')
    startViewAs()
    try {
      m = await mount(shell, { fixtures: true, entries: (server) => (seed(server), ['/s/default/f/Notes']) })
      await settle(() => document.querySelectorAll('[data-slot="phone-rows"] > li').length === 4, 'the rows')
      await new Promise((r) => setTimeout(r, 100))
      expect(m.requests.some((r) => r.url.includes('/favorites'))).toBe(false)
      expect(document.querySelector('[data-slot="favourite-mark"]')).toBeNull()
    } finally {
      forgetViewAs()
      sessionStorage.clear()
      restore()
    }
  })

  it('is rows of a title with a small line of time, tags and sources, and sort and filter behind one button', async () => {
    const restore = phone()
    try {
      m = await mount(shell, { fixtures: true, entries: (server) => (seed(server), ['/s/default/f/Notes']) })
      await settle(() => document.querySelector('[data-slot="phone-rows"]') !== null, 'the rows')
      expect(document.querySelector('table')).toBeNull()
      const rows = [...document.querySelectorAll('[data-slot="phone-rows"] > li')]
      expect(rows).toHaveLength(4)
      const bravo = rows.find((r) => r.textContent?.includes('Bravo'))!
      expect(bravo.querySelector('time')).not.toBeNull()
      expect(bravo.textContent).toContain('x')
      expect(bravo.textContent).toContain('电影')
      // A source chip is cut with an ellipsis rather than widen the row: a long address never scrolls the page sideways.
      const chip = [...bravo.querySelectorAll('[data-slot="source-chip"]')].find((c) => c.textContent === '电影')!
      expect(chip.className).toMatch(/\btruncate\b/)
      expect(chip.className).toMatch(/\bmax-w-full\b/)
      expect(chip.getAttribute('title')).toBe('电影')
      // A row has one button of its own, the "…" menu at 44px: no star on a page that is not a favourite.
      expect(bravo.querySelectorAll('button')).toHaveLength(1)
      expect(bravo.querySelector('button')!.className).toMatch(/\bsize-11\b/)
      expect(bravo.querySelector('[data-slot="row-star"], [data-slot="favourite-mark"]')).toBeNull()
      // The rows are separated by hairlines, not drawn as cards.
      expect(document.querySelector('[data-slot="phone-rows"]')!.className).toMatch(/divide-y/)
      expect(bravo.className).not.toMatch(/rounded|border/)
      const button = document.querySelector('[data-slot="filter-button"]')!
      expect(button.textContent).toContain(t.ftable.sortAndFilter)
      await click(button)
      await settle(() => document.querySelector(`select[aria-label="${t.list.sort}"]`) !== null, 'the sort inside it')
    } finally {
      restore()
    }
  })
})
