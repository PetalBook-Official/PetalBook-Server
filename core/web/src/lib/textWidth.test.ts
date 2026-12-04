import { afterEach, describe, expect, it } from 'vitest'
import { forgetTextWidths, keptTextWidths, setTextMeasure, textWidth } from './textWidth'

afterEach(() => setTextMeasure(undefined))

describe('textWidth', () => {
  it('measures a text once per font and keeps it', () => {
    const asked: string[] = []
    setTextMeasure((text, font) => (asked.push(`${font}|${text}`), text.length * (font === 'big' ? 10 : 6)))
    expect(textWidth('abc', 'small')).toBe(18)
    expect(textWidth('abc', 'small')).toBe(18)
    expect(textWidth('abc', 'big')).toBe(30)
    expect(textWidth('项目', 'small')).toBe(12)
    expect(asked).toEqual(['small|abc', 'big|abc', 'small|项目'])
    expect(keptTextWidths()).toBe(3)
  })

  it('measures again after a font has loaded', () => {
    let scale = 6
    setTextMeasure((text) => text.length * scale)
    expect(textWidth('abcd', 'f')).toBe(24)
    scale = 7
    expect(textWidth('abcd', 'f')).toBe(24)
    forgetTextWidths()
    expect(textWidth('abcd', 'f')).toBe(28)
  })

  it('says it cannot measure where there is no canvas (jsdom), rather than guessing', () => {
    expect(textWidth('abc', '12px sans-serif')).toBeNull()
    setTextMeasure(null)
    expect(textWidth('abc', '12px sans-serif')).toBeNull()
  })
})
