import { describe, expect, it } from 'vitest'
import cases from '../../../internal/page/testdata/excerpts.json'
import { excerptOf } from './excerpt'

describe('excerptOf', () => {
  // The cases the server's excerpt builder is tested with (internal/page/testdata/excerpts.json).
  it.each(cases)('matches the server: $name', ({ body, excerpt }) => {
    expect(excerptOf(body)).toBe(excerpt)
  })

  it('counts the marker inside the 400 characters', () => {
    const ex = excerptOf('- [x] ' + '花'.repeat(600))
    expect(Array.from(ex)).toHaveLength(400)
    expect(ex.startsWith('[x] 花')).toBe(true)
  })
})
