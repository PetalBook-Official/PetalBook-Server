// @vitest-environment jsdom
import { afterEach, beforeAll, describe, expect, it } from 'vitest'
import { act, useLayoutEffect, useState } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { MainWidthProvider, useMainBelow } from './use-main-width'
import { installDomShims } from '@/testing/harness'

// What a page draws from the width of the main column is right from its first frame: the width is read when the
// column is there, before anything is painted, not in an effect after it (a narrow window drew a folder as a table for
// one frame, then as a phone's rows).

beforeAll(() => installDomShims())

let root: Root | undefined
let host: HTMLElement | undefined
afterEach(async () => {
  await act(async () => root?.unmount())
  host?.remove()
  root = host = undefined
})

function column(width: number) {
  const el = document.createElement('div')
  Object.defineProperty(el, 'clientWidth', { configurable: true, get: () => width })
  return el
}

describe('the width of the main column', () => {
  it('is known in the first render once the column is there', async () => {
    const seen: boolean[] = []
    function Probe() {
      const below = useMainBelow(600)
      seen.push(below)
      return null
    }
    host = document.createElement('div')
    document.body.appendChild(host)
    root = createRoot(host)
    const el = column(420)
    await act(async () =>
      root!.render(
        <MainWidthProvider el={el}>
          <Probe />
        </MainWidthProvider>,
      ),
    )
    expect(seen.length).toBeGreaterThan(0)
    expect(seen.every((b) => b)).toBe(true)
  })

  it('is right in the commit that attaches the column, as the shell attaches it (by a ref)', async () => {
    // What each commit showed, read where the browser has not painted yet (a layout effect).
    const committed: boolean[] = []
    function Probe() {
      const below = useMainBelow(600)
      useLayoutEffect(() => void committed.push(below))
      return null
    }
    function Shell() {
      const [el, setEl] = useState<HTMLElement | null>(null)
      return (
        <div
          ref={(node) => {
            if (!node) return setEl(null)
            Object.defineProperty(node, 'clientWidth', { configurable: true, get: () => 420 })
            setEl(node)
          }}
        >
          <MainWidthProvider el={el}>
            <Probe />
          </MainWidthProvider>
        </div>
      )
    }
    window.innerWidth = 420
    host = document.createElement('div')
    document.body.appendChild(host)
    root = createRoot(host)
    await act(async () => root!.render(<Shell />))
    // Before the column is there the screen's width stands for it (the column is never wider), so even the first
    // commit, before the ref, is not drawn as wide.
    expect(committed.every((b) => b)).toBe(true)
  })
})

describe('a part of the page that does not render again when the column arrives', () => {
  it('is still told its width', async () => {
    const seen: boolean[] = []
    function Probe() {
      const below = useMainBelow(600)
      seen.push(below)
      return <i>{String(below)}</i>
    }
    // Made once: React keeps it as it is when the shell renders again with the column.
    const probe = <Probe />
    function Shell() {
      const [el, setEl] = useState<HTMLElement | null>(null)
      return (
        <div
          ref={(node) => {
            if (!node) return setEl(null)
            Object.defineProperty(node, 'clientWidth', { configurable: true, get: () => 420 })
            setEl(node)
          }}
        >
          <MainWidthProvider el={el}>{probe}</MainWidthProvider>
        </div>
      )
    }
    window.innerWidth = 1280
    host = document.createElement('div')
    document.body.appendChild(host)
    root = createRoot(host)
    await act(async () => root!.render(<Shell />))
    expect(host.querySelector('i')!.textContent).toBe('true')
  })
})
