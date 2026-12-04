// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { act } from 'react'
import { t } from '@/i18n'
import { apiErrorText } from '@/i18n/apiErrors'
import { sharedSpace } from '@/api/fixtures/data/model'
import { FileOpsProvider } from '@/components/files/FileOps'
import { QuickCaptureProvider } from '@/components/layout/QuickCapture'
import { SidebarProvider } from '@/components/ui/sidebar'
import PageEditor from '@/pages/PageEditor'
import { listShell, sender, type Send } from '@/testing/listKit'
import { byLabel, click, installDomShims, mount, press, settle, type FxMounted } from '@/testing/harness'

// The pinned section of a folder: what comes first, how it is put in order (buttons, keys, dragging), what happens
// when somebody else changed the pins meanwhile, who sees the controls, and how it is laid out on a phone and a tablet.
// jsdom has no layout, so the widths are checked by the classes that decide them and by the width given to matchMedia.

beforeAll(installDomShims)
beforeEach(() => localStorage.clear())

let m: FxMounted | undefined
let restoreMedia: (() => void) | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
  restoreMedia?.()
  restoreMedia = undefined
})

// A screen under 768 px wide, or one of a tablet's 768 px (which is not a phone).
function width(px: number) {
  const real = window.matchMedia
  window.matchMedia = ((query: string) => ({
    matches: px < 768 && /max-width: 767px/.test(query),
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

interface Scene {
  ids: string[]
  send: Send
}

async function open(
  options: { path?: string; readOnly?: boolean; pin?: number[]; layout?: 'cards'; before?: (s: Scene) => void } = {},
) {
  let scene!: Scene
  m = await mount(listShell, {
    fixtures: {
      mode: 'single',
      empty: true,
      data: options.readOnly
        ? (d) => {
            d.spaces[0].info.permissions = ['read']
            d.spaces[0].info.role = 'viewer'
          }
        : undefined,
    },
    entries: (server) => {
      const send = sender(server)
      send('POST', '/folders', { path: '文案' })
      const ids = ['甲', '乙', '丙', '丁', '戊'].map(
        (title) =>
          (
            send('POST', '/pages', { folder: '文案', meta: { title, tags: ['常用'] }, body: `${title}\n` }).body as {
              id: string
            }
          ).id,
      )
      for (const i of options.pin ?? []) send('POST', '/folders/pins', { folder: '文案', pin: ids[i] })
      scene = { ids, send }
      options.before?.(scene)
      return [options.path ?? '/s/default/f/文案']
    },
  })
  await settle(() => document.querySelector('[data-file-key^="p:"]') !== null, 'the listing')
  return scene
}

const section = () => document.querySelector<HTMLElement>('[data-slot="pinned-section"]')
const pinnedTitles = () =>
  [...(section()?.querySelectorAll('li[data-pin] [data-file-key]') ?? [])].map((e) => e.textContent?.slice(0, 1))
const pinnedIds = () =>
  [...(section()?.querySelectorAll<HTMLElement>('li[data-pin]') ?? [])].map((e) => e.getAttribute('data-pin')!)
const rowKeys = () =>
  [...document.querySelectorAll<HTMLElement>('[data-file-key^="p:"]')]
    .filter((e) => !section()?.contains(e))
    .map((e) => e.getAttribute('data-file-key')!.slice(2))
const orderRequests = () => m!.requests.filter((r) => r.method === 'PUT' && r.url.endsWith('/folders/pins'))
const action = (id: string, which: 'up' | 'down') =>
  section()!.querySelector<HTMLButtonElement>(`li[data-pin="${id}"] [data-pin-action="${which}"]`)!
const listQueries = () =>
  m!.requests
    .filter((r) => r.method === 'GET' && /\/pages\?/.test(r.url))
    .map((r) => new URL(r.url, 'http://x').searchParams)

// A drag from one pinned row onto another, the way a browser sends the events.
async function drag(from: Element, to: Element) {
  const event = (type: string) => {
    const e = new Event(type, { bubbles: true, cancelable: true })
    Object.defineProperty(e, 'dataTransfer', {
      value: { setData() {}, getData: () => '', effectAllowed: '', dropEffect: '' },
    })
    return e
  }
  await act(async () => void from.dispatchEvent(event('dragstart')))
  await act(async () => void to.dispatchEvent(event('dragover')))
  await act(async () => void to.dispatchEvent(event('drop')))
  await act(async () => void from.dispatchEvent(event('dragend')))
}

describe('the pinned section', () => {
  it('comes first, in the order of the pins, and the rows leave those pages out', async () => {
    const s = await open({ pin: [3, 1] })
    expect(section()!.querySelector('h2')!.textContent).toBe(t.pins.heading)
    expect(pinnedIds()).toEqual([s.ids[3], s.ids[1]])
    expect(pinnedTitles()).toEqual(['丁', '乙'])
    expect(rowKeys().sort()).toEqual([s.ids[0], s.ids[2], s.ids[4]].sort())
    // The listing asked for it; the section comes before the rows.
    expect(listQueries().some((q) => q.get('pins') === 'first' && q.get('folder') === '文案')).toBe(true)
    const all = [...document.querySelectorAll('[data-file-key^="p:"]')]
    expect(section()!.contains(all[0])).toBe(true)
  })

  it('is not there when nothing is pinned, nor in a listing that a filter narrows', async () => {
    await open()
    expect(section()).toBeNull()
    await m!.unmount()
    m = undefined
    await open({ path: '/s/default/t/常用', pin: [0] })
    expect(section()).toBeNull()
    expect(listQueries().every((q) => !q.has('pins'))).toBe(true)
  })

  it('marks a pinned page where there is no section', async () => {
    const s = await open({ path: '/s/default/t/常用', pin: [2] })
    const mark = document.querySelector(`[data-file-key="p:${s.ids[2]}"] [data-slot="pin-mark"]`)
    expect(mark?.getAttribute('aria-label')).toBe(t.pins.mark)
    expect(document.querySelectorAll('[data-slot="pin-mark"]')).toHaveLength(1)
  })

  it('moves a page down and up with the buttons, which are disabled at the ends', async () => {
    const s = await open({ pin: [0, 1, 2] })
    expect(action(s.ids[0], 'up').disabled).toBe(true)
    expect(action(s.ids[2], 'down').disabled).toBe(true)
    expect(action(s.ids[0], 'down').getAttribute('aria-label')).toBe(t.pins.moveDownLabel('甲'))
    await click(action(s.ids[0], 'down'))
    await settle(() => pinnedIds()[0] === s.ids[1], 'the new order')
    expect(pinnedIds()).toEqual([s.ids[1], s.ids[0], s.ids[2]])
    const sent = JSON.parse(orderRequests()[0].body!)
    expect(sent).toMatchObject({ folder: '文案', pins: [s.ids[1], s.ids[0], s.ids[2]] })
    expect(sent.baseRev).toMatch(/^[0-9a-f]{40}$/)
    await click(action(s.ids[2], 'up'))
    await settle(() => pinnedIds()[1] === s.ids[2], 'moved up')
    expect(pinnedIds()).toEqual([s.ids[1], s.ids[2], s.ids[0]])
  })

  it('moves a page with Alt+Up and Alt+Down on its row', async () => {
    const s = await open({ pin: [0, 1] })
    const row = section()!.querySelector<HTMLElement>(`li[data-pin="${s.ids[1]}"]`)!
    await press(row, 'ArrowUp', { altKey: true })
    await settle(() => pinnedIds()[0] === s.ids[1], 'moved by key')
    // Without Alt nothing moves.
    await press(row, 'ArrowDown')
    expect(orderRequests()).toHaveLength(1)
    await press(row, 'ArrowDown', { altKey: true })
    await settle(() => pinnedIds()[0] === s.ids[0], 'moved back')
  })

  it('sends the order of a drag of one row onto another', async () => {
    const s = await open({ pin: [0, 1, 2] })
    const rows = (id: string) => section()!.querySelector<HTMLElement>(`li[data-pin="${id}"]`)!
    await drag(rows(s.ids[0]), rows(s.ids[2]))
    await settle(() => pinnedIds()[2] === s.ids[0], 'the dropped order')
    expect(JSON.parse(orderRequests()[0].body!).pins).toEqual([s.ids[1], s.ids[2], s.ids[0]])
    expect(pinnedIds()).toEqual([s.ids[1], s.ids[2], s.ids[0]])
  })

  it('reads the pins again and makes the move once more when somebody changed them meanwhile', async () => {
    const s = await open({ pin: [0, 1] })
    // Another person pins a third page after this one loaded the section.
    s.send('POST', '/folders/pins', { folder: '文案', pin: s.ids[2] })
    await click(action(s.ids[0], 'down'))
    await settle(() => orderRequests().length === 2, 'the second try')
    const [first, second] = orderRequests().map((r) => JSON.parse(r.body!))
    expect(first.pins).toEqual([s.ids[1], s.ids[0]])
    // The same move on the pins as they are now: 甲 one place down.
    expect(second.pins).toEqual([s.ids[1], s.ids[0], s.ids[2]])
    expect(second.baseRev).not.toBe(first.baseRev)
    await settle(() => pinnedIds().length === 3 && pinnedIds()[0] === s.ids[1], 'the result')
    expect(pinnedIds()).toEqual([s.ids[1], s.ids[0], s.ids[2]])
  })

  it('tells the person when the move no longer makes sense after the pins changed', async () => {
    const s = await open({ pin: [0, 1] })
    s.send('POST', '/folders/pins', { folder: '文案', unpin: s.ids[0] })
    await click(action(s.ids[0], 'down'))
    await settle(() => document.body.textContent?.includes(t.pins.reorderFailed) === true, 'the notice')
    expect(orderRequests()).toHaveLength(1)
  })

  it('reads the listing again from the top, once, when the pins changed before the next page', async () => {
    const s = await open({
      pin: [0],
      before: (sc) => {
        for (let i = 0; i < 55; i++)
          sc.send('POST', '/pages', { folder: '文案', meta: { title: `多${i}` }, body: 'x\n' })
      },
    })
    const loadMore = () =>
      [...document.querySelectorAll<HTMLButtonElement>('button')].find((b) => b.textContent === t.list.loadMore)
    await settle(() => loadMore() !== undefined, 'the button for more')
    // Somebody else pins a page after the first page was loaded.
    s.send('POST', '/folders/pins', { folder: '文案', pin: s.ids[4] })
    const before = listQueries().length
    await click(loadMore())
    await settle(() => pinnedIds().includes(s.ids[4]), 'the section as it is now')
    const asked = listQueries().slice(before)
    // The next page was refused, the first page was read again, and nothing more without the person asking.
    expect(asked.map((q) => q.has('cursor'))).toEqual([true, false])
    expect(document.body.textContent).not.toContain(t.list.loadingMore)
    // The rows leave both pinned pages out, and the next page now comes.
    expect(rowKeys()).not.toContain(s.ids[4])
    await click(loadMore())
    await settle(() => rowKeys().length === 58, 'every row')
    expect(new Set(rowKeys()).size).toBe(58)
  })

  it('has no buttons and cannot be dragged for someone who cannot write', async () => {
    await open({ pin: [0, 1], readOnly: true })
    expect(section()).not.toBeNull()
    expect(section()!.querySelectorAll('[data-pin-action]')).toHaveLength(0)
    expect(section()!.querySelector('li[data-pin]')!.getAttribute('draggable')).toBeNull()
  })
})

describe('pinning from the menu', () => {
  const menuItems = () => [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].map((i) => i.textContent)
  const openMenu = async (id: string) => {
    await act(async () => {
      document
        .querySelector(`[data-file-key="p:${id}"] a`)!
        .dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 40, clientY: 40 }))
    })
    await settle(() => menuItems().length > 0, 'the menu')
  }
  const item = (text: string) =>
    [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find((i) => i.textContent === text)

  it('offers Pin to top for a page, which then shows in the section, and Unpin for a pinned one', async () => {
    const s = await open({ pin: [0] })
    await openMenu(s.ids[2])
    expect(menuItems()).toContain(t.pins.pin)
    expect(menuItems()).not.toContain(t.pins.unpin)
    await click(item(t.pins.pin))
    await settle(() => pinnedIds().includes(s.ids[2]), 'the page in the section')
    expect(
      JSON.parse(m!.requests.find((r) => r.method === 'POST' && r.url.endsWith('/folders/pins'))!.body!),
    ).toMatchObject({
      folder: '文案',
      pin: s.ids[2],
    })
    await act(async () => void document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })))
    await settle(() => menuItems().length === 0, 'closed')
    await openMenu(s.ids[0])
    expect(menuItems()).toContain(t.pins.unpin)
    await click(item(t.pins.unpin))
    await settle(() => !pinnedIds().includes(s.ids[0]), 'the page out of the section')
  })

  it('says the folder has as many pins as it may when it is full', async () => {
    const s = await open({
      before: (sc) => {
        for (let i = 0; i < 20; i++) {
          const id = (
            sc.send('POST', '/pages', { folder: '文案', meta: { title: `满${i}` }, body: 'x\n' }).body as { id: string }
          ).id
          sc.send('POST', '/folders/pins', { folder: '文案', pin: id })
        }
      },
    })
    await openMenu(s.ids[0])
    await click(item(t.pins.pin))
    const limit = apiErrorText('pin_limit', {}, '')!
    await settle(() => document.body.textContent?.includes(limit) === true, 'the limit in the notice')
  })

  it('is not in the menu for someone who cannot write', async () => {
    const s = await open({ readOnly: true })
    await openMenu(s.ids[0])
    expect(menuItems()).not.toContain(t.pins.pin)
    expect(menuItems()).not.toContain(t.pins.unpin)
  })
})

describe('pinning from the page', () => {
  it('says the folder has as many pins as it may when it is full', async () => {
    let opened = ''
    m = await mount(null, {
      signIn: true,
      fixtures: { mode: 'accounts' },
      entries: (fx) => {
        const space = sharedSpace(fx.data, 'editor').info.id
        const owner = fx.on(space)
        const make = (title: string) =>
          (owner('POST', '/pages', { folder: 'Notes', meta: { title }, body: '正文' }).body as { id: string }).id
        for (let i = 0; i < 20; i++) owner('POST', '/folders/pins', { folder: 'Notes', pin: make(`满${i}`) })
        opened = make('当前页')
        return [`/s/${space}/p/${opened}`]
      },
      routes: [
        {
          path: '/s/:space/p/:id',
          element: (
            <SidebarProvider>
              <QuickCaptureProvider>
                <FileOpsProvider>
                  <PageEditor />
                </FileOpsProvider>
              </QuickCaptureProvider>
            </SidebarProvider>
          ),
        },
      ],
    })
    await settle(() => byLabel(t.editor.more) !== null, 'the editor')
    await click(byLabel(t.editor.more))
    const pinItem = () =>
      [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find((i) => i.textContent === t.pins.pin)
    await settle(() => pinItem() !== undefined, 'the menu')
    await click(pinItem())
    const limit = apiErrorText('pin_limit', {}, '')!
    await settle(() => document.body.textContent?.includes(limit) === true, 'the limit in the notice')
    expect(opened).not.toBe('')
  })
})

describe('on a phone and a tablet', () => {
  const check = () => {
    const rows = [...section()!.querySelectorAll<HTMLElement>('li[data-pin]')]
    expect(rows.length).toBe(2)
    for (const row of rows) {
      // One flex row that may shrink, the row or card beside the buttons, and nothing that scrolls sideways.
      expect(row.className).toMatch(/\bflex\b/)
      expect(row.className).toMatch(/\bmin-w-0\b/)
      expect(row.querySelector(':scope > ul')!.className).toMatch(/\bmin-w-0\b/)
      for (const b of row.querySelectorAll('[data-pin-action]')) {
        expect(b.className).toMatch(/max-md:size-11/)
        expect(b.className).toMatch(/pointer-coarse:size-11/)
      }
    }
    expect(section()!.className).not.toMatch(/overflow-x/)
    expect(section()!.querySelector('ul')!.className).not.toMatch(/overflow-x/)
    // The buttons are in the tab order: they are real buttons, not shown only on hover.
    expect(section()!.querySelector('[data-pin-action]')!.className).toMatch(/pointer-coarse:opacity-100/)
  }

  it('375 px: the same rows, with buttons of 44 px', async () => {
    width(375)
    await open({ pin: [0, 1] })
    check()
  })

  it('768 px: the same rows, with buttons of 44 px on a touch screen', async () => {
    width(768)
    await open({ pin: [0, 1] })
    check()
  })
})
