// Writes the search words of the Lucide icons the web app ships (src/lib/icons/iconTags.json), keyed by the names the
// app uses (the same as internal/icons/lucide.txt). The words are Lucide's own: the `tags.json` that lucide-static
// ships at the version of lucide-react in package.json. lucide-static is not a dependency of the app; fetch it
// beside, not into, the project, then run this after upgrading lucide-react:
//   (cd "$(mktemp -d)" && npm pack lucide-static@<version> && tar xzf lucide-static-*.tgz package/tags.json)
//   node scripts/lucide-tags.mjs <that dir>/package/tags.json > src/lib/icons/iconTags.json
// A name without words in that file (a new alias, or an icon that was renamed) keeps the words it had in the file
// being replaced, so a rename never costs an icon its search words.
import { readFileSync } from 'node:fs'
import { icons } from 'lucide-react'

const kebab = (s) =>
  s
    .replace(/([a-z0-9])([A-Z])/g, '$1-$2')
    .replace(/([A-Za-z])(\d)/g, '$1-$2')
    .toLowerCase()
const squash = (s) => s.replace(/-/g, '').toLowerCase()

const source = JSON.parse(readFileSync(process.argv[2], 'utf8'))
const old = JSON.parse(readFileSync(new URL('../src/lib/icons/iconTags.json', import.meta.url), 'utf8'))

// lucide-static names its icons `a-arrow-down`, the component is `AArrowDown`: both squash to the same text.
const bySquashed = new Map(Object.entries(source).map(([name, words]) => [squash(name), words]))
const oldBySquashed = new Map(Object.entries(old).map(([name, words]) => [squash(name), words]))

const out = {}
for (const key of Object.keys(icons)) {
  const name = kebab(key)
  const words = bySquashed.get(squash(key))
  out[name] = Array.isArray(words) ? words.join(' ') : (oldBySquashed.get(squash(key)) ?? '')
}
const sorted = Object.fromEntries(Object.entries(out).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0)))
process.stdout.write(JSON.stringify(sorted, null, 2) + '\n')
