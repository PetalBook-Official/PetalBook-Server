// @vitest-environment jsdom
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, describe, expect, it } from 'vitest'
import { useKeyboardOpen } from './use-visual-viewport'

// The keyboard's state is a yes or no: what shows it is drawn again when it changes, not on every scroll of the
// visual viewport.

;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

const listeners = new Set<() => void>()
const vv = {
  height: 800,
  width: 375,
  offsetTop: 0,
  offsetLeft: 0,
  scale: 1,
  addEventListener: (_t: string, f: () => void) => void listeners.add(f),
  removeEventListener: (_t: string, f: () => void) => void listeners.delete(f),
}
Object.defineProperty(window, 'visualViewport', { value: vv, configurable: true })
Object.defineProperty(window, 'innerHeight', { value: 800, configurable: true })

const change = (patch: Partial<typeof vv>) =>
  act(async () => {
    Object.assign(vv, patch)
    listeners.forEach((f) => f())
  })

let unmount: (() => void) | null = null
afterEach(() => {
  unmount?.()
  unmount = null
  Object.assign(vv, { height: 800, offsetTop: 0 })
})

async function render(node: React.ReactNode) {
  const host = document.createElement('div')
  document.body.appendChild(host)
  const root = createRoot(host)
  await act(async () => root.render(node))
  unmount = () => {
    act(() => root.unmount())
    host.remove()
  }
}

describe('the keyboard as a yes or no', () => {
  it('draws again only when the keyboard comes or goes, not as the viewport scrolls or resizes', async () => {
    let renders = 0
    let open = false
    function Probe() {
      renders++
      open = useKeyboardOpen()
      return null
    }
    await render(<Probe />)
    const first = renders
    await change({ height: 400 })
    expect(open).toBe(true)
    expect(renders).toBe(first + 1)
    for (let i = 1; i <= 10; i++) await change({ offsetTop: i * 7, height: 400 - i })
    expect(renders).toBe(first + 1)
    await change({ height: 800, offsetTop: 0 })
    expect(open).toBe(false)
    expect(renders).toBe(first + 2)
  })
})
