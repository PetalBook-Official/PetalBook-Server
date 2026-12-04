import { describe, expect, it } from 'vitest'
import tags from './iconTags.json'
import { CORE_ICONS } from './coreIcons'
import { ALL_NAMES, SEARCH_TEXT } from './lucideAll'

// What the picker finds a name by is its Lucide tags; iconTags.json is built again (scripts/lucide-tags.mjs) when
// lucide-react is upgraded, and an icon Lucide renamed must not lose its words in between.
const find = (word: string) => ALL_NAMES.filter((n) => SEARCH_TEXT[n].includes(word))

describe('the search words of the icons', () => {
  it('has at least one tag for every icon of the core set', () => {
    const words = tags as Record<string, string>
    const bare = Object.keys(CORE_ICONS).filter((n) => !words[n]?.trim())
    expect(bare).toEqual([])
  })

  it('has a tag for every icon of the whole set', () => {
    const words = tags as Record<string, string>
    expect(ALL_NAMES.filter((n) => !words[n]?.trim())).toEqual([])
  })

  it('finds an icon by the common old words', () => {
    for (const word of ['bike', 'bicycle', 'link', 'unlink', 'accessibility']) {
      expect(find(word), word).not.toHaveLength(0)
    }
    // The cycling icon, whatever Lucide calls it now, is found by "bicycle".
    expect(find('bicycle').some((n) => n === 'bike' || n.includes('cycling'))).toBe(true)
    expect(find('unlink')).toContain('unlink')
    expect(find('accessibility')).toContain('accessibility')
  })
})
