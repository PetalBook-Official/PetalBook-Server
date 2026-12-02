// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'

// A stand-in ResizeObserver that counts how many are made and lets a test deliver entries.
class FakeObserver {
  static made: FakeObserver[] = []
  targets = new Set<Element>()
  cb: ResizeObserverCallback
  constructor(cb: ResizeObserverCallback) {
    this.cb = cb
    FakeObserver.made.push(this)
  }
  observe(el: Element) {
    this.targets.add(el)
  }
  unobserve(el: Element) {
    this.targets.delete(el)
  }
  disconnect() {
    this.targets.clear()
  }
  fire(els: Element[]) {
    this.cb(
      els.map((target) => ({ target }) as ResizeObserverEntry),
      this as unknown as ResizeObserver,
    )
  }
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.resetModules()
  FakeObserver.made = []
})

const load = async () => {
  vi.stubGlobal('ResizeObserver', FakeObserver)
  return import('./sizeObserver')
}

describe('observeSize', () => {
  it('makes one observer for any number of elements, and calls each listener once per change', async () => {
    const { observeSize, observedCount } = await load()
    const els = Array.from({ length: 300 }, () => document.createElement('span'))
    const calls = new Map<number, number>()
    const stops = els.map((el, i) => observeSize(el, () => calls.set(i, (calls.get(i) ?? 0) + 1)))
    expect(FakeObserver.made).toHaveLength(1)
    expect(observedCount()).toBe(300)
    FakeObserver.made[0].fire([els[3], els[7]])
    expect([...calls.entries()]).toEqual([
      [3, 1],
      [7, 1],
    ])
    stops.forEach((stop) => stop())
    expect(observedCount()).toBe(0)
    expect(FakeObserver.made[0].targets.size).toBe(0)
  })

  it('runs a listener that watches two elements once when both change together', async () => {
    const { observeSize } = await load()
    const [a, b] = [document.createElement('span'), document.createElement('span')]
    let n = 0
    const l = () => n++
    observeSize(a, l)
    observeSize(b, l)
    FakeObserver.made[0].fire([a, b])
    expect(n).toBe(1)
  })
})
