import { describe, expect, it } from 'vitest'
import { defaultOpen, rememberSidebar, sidebarOpenAt, widthClass } from './sidebarMemory'

function memory(initial: Record<string, string> = {}) {
  const data = { ...initial }
  return {
    data,
    getItem: (k: string) => data[k] ?? null,
    setItem: (k: string, v: string) => void (data[k] = v),
  }
}

describe('widthClass', () => {
  it('cuts at 768 and 1024', () => {
    expect([320, 375, 767].map(widthClass)).toEqual(['phone', 'phone', 'phone'])
    expect([768, 820, 1023].map(widthClass)).toEqual(['tablet', 'tablet', 'tablet'])
    expect([1024, 1280, 1440].map(widthClass)).toEqual(['desktop', 'desktop', 'desktop'])
  })
})

describe('the sidebar beside the page', () => {
  it('starts collapsed on a tablet and open on a desktop', () => {
    const m = memory()
    expect(defaultOpen('tablet')).toBe(false)
    expect(sidebarOpenAt('tablet', m)).toBe(false)
    expect(sidebarOpenAt('desktop', m)).toBe(true)
  })

  it('is a drawer on a phone that starts shut and is never remembered', () => {
    const m = memory()
    rememberSidebar('phone', true, m)
    expect(m.data).toEqual({})
    expect(sidebarOpenAt('phone', m)).toBe(false)
  })

  it('keeps a choice for its own width class only', () => {
    const m = memory()
    rememberSidebar('tablet', true, m)
    expect(sidebarOpenAt('tablet', m)).toBe(true)
    expect(sidebarOpenAt('desktop', m)).toBe(true)
    rememberSidebar('desktop', false, m)
    expect(sidebarOpenAt('desktop', m)).toBe(false)
    // The tablet's choice is still its own.
    expect(sidebarOpenAt('tablet', m)).toBe(true)
  })

  it('ignores what it cannot read and falls back to the default', () => {
    expect(sidebarOpenAt('tablet', memory({ 'pb.sidebar.tablet': 'yes' }))).toBe(false)
    expect(sidebarOpenAt('desktop', null)).toBe(true)
    const broken = {
      getItem: () => {
        throw new Error('blocked')
      },
    }
    expect(sidebarOpenAt('desktop', broken)).toBe(true)
    expect(() =>
      rememberSidebar('desktop', false, {
        setItem: () => {
          throw new Error('full')
        },
      }),
    ).not.toThrow()
  })
})
