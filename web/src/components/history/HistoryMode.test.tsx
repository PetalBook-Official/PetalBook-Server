// @vitest-environment jsdom
import { afterEach, beforeAll, describe, expect, it } from 'vitest'
import { MainWidthProvider } from '@/hooks/use-main-width'
import { sharedSpace } from '@/api/fixtures/data/model'
import { t } from '@/i18n'
import { installDomShims, mount, type FxMounted } from '@/testing/harness'
import HistoryMode from './HistoryMode'

// The list of versions sits beside the page where the main column has room for it, and behind a button that opens
// it in a sheet where it has not. Whatever the width, exactly one of the two is there: never both, never neither
// (a person must always be able to reach a version to look at or go back to).

beforeAll(() => installDomShims())

let m: FxMounted | undefined
afterEach(async () => {
  await m?.unmount()
  m = undefined
})

// The main column, `width` wide (jsdom lays nothing out, so its width is said here).
function column(width: number) {
  const el = document.createElement('div')
  Object.defineProperty(el, 'clientWidth', { configurable: true, get: () => width })
  return el
}

const shownList = () => {
  const aside = document.querySelector<HTMLElement>(`aside[aria-label="${t.history.list}"]`)
  // Hidden by a class (a breakpoint that does not hold in the test) is hidden.
  return !!aside && !aside.className.split(/\s+/).includes('hidden')
}
const shownOpener = () =>
  [...document.querySelectorAll('button')].some((b) => b.textContent?.startsWith(t.history.openList(0).split('(')[0]))

describe('the version list and its opener', () => {
  for (const width of [360, 512, 600, 735, 736, 768, 1009, 1200]) {
    it(`exactly one of them is there with a main column ${width}px wide`, async () => {
      m = await mount(
        <MainWidthProvider el={column(width)}>
          <HistoryMode
            space={sharedSpace}
            pageId="p-none"
            getCurrent={() => ({ meta: {}, body: '' })}
            saveState="saved"
            onClose={() => {}}
            onRestore={async () => false}
          />
        </MainWidthProvider>,
        { fixtures: true },
      )
      const list = shownList()
      const opener = shownOpener()
      expect([list, opener]).toEqual(width < 736 ? [false, true] : [true, false])
    })
  }
})
