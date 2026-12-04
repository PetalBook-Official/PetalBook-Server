// The width of a text in a font, as a canvas measures it: one shared 2D context and one cache for the whole app, so a
// list that sizes hundreds of chips reads no layout for them (the narrow rows, lib/narrowRow). A text is measured once
// per font; the cache is forgotten when a font finishes loading, since the same font name then draws other glyphs.

export type Measure = (text: string, font: string) => number

// Beyond this many texts the cache starts over: a space has a bounded number of tags, but nothing should grow forever.
const LIMIT = 20_000

// Font, then text: a lookup never builds a key out of the (long) font string.
const cache = new Map<string, Map<string, number>>()
let kept = 0
let measure: Measure | null | undefined

function canvasMeasure(): Measure | null {
  // jsdom has a canvas element without a context, and says so on the console: tests get no measure (or set one).
  if (typeof document === 'undefined' || /jsdom/i.test(navigator.userAgent)) return null
  const ctx = document.createElement('canvas').getContext('2d')
  if (!ctx) return null
  let font = ''
  return (text, f) => {
    if (f !== font) ctx.font = font = f
    return ctx.measureText(text).width
  }
}

/** The width of `text` in `font` (a CSS font shorthand, as fontOf gives), or null where nothing can measure. */
export function textWidth(text: string, font: string): number | null {
  if (measure === undefined) measure = canvasMeasure()
  if (measure === null) return null
  let texts = cache.get(font)
  let w = texts?.get(text)
  if (w === undefined) {
    if (kept >= LIMIT) forgetTextWidths()
    if (!texts || !cache.has(font)) cache.set(font, (texts = new Map()))
    w = measure(text, font)
    texts.set(text, w)
    kept++
  }
  return w
}

/** Forgets every width (a font has finished loading, and draws differently from the fallback measured before). */
export function forgetTextWidths() {
  cache.clear()
  kept = 0
}

/** How many widths are kept (for tests). */
export const keptTextWidths = () => kept

/** Sets what measures (tests); null measures nothing, undefined goes back to the canvas. */
export function setTextMeasure(m: Measure | null | undefined) {
  measure = m
  forgetTextWidths()
}

/** The font of `el` as a canvas takes it: style, weight, size and family (no line height, no stretch). */
export function fontOf(el: Element): string {
  const s = getComputedStyle(el)
  return `${s.fontStyle} ${s.fontWeight} ${s.fontSize} ${s.fontFamily}`
}
