// The stores that are open in this tab, and the things done to a copy as a whole: choosing what a space keeps,
// deleting it, deleting everything an account has on this device.

import { deleteDb } from './idb'
import { isOwnerOf, tenantOfOwner } from './owner'
import { DB_PREFIX, dbName, dropEntry, entryOf, ownersOf, spacesOf } from './registry'
import { DEFAULT_CONFIG, OfflineStore, type OfflineConfig } from './store'

const open = new Map<string, Promise<OfflineStore>>()
const keyOf = (user: string, space: string) => `${user}\u0000${space}`

// The store of a space, opened (and made, if the space had none and `create` says so).
export async function storeFor(user: string, space: string, create = true): Promise<OfflineStore> {
  const k = keyOf(user, space)
  let p = open.get(k)
  if (p) {
    const s = await p.catch(() => undefined)
    if (s && !s.closed) return s
    if (open.get(k) === p) open.delete(k)
  }
  p = OfflineStore.open(user, space, create)
  open.set(k, p)
  try {
    return await p
  } catch (e) {
    open.delete(k)
    throw e
  }
}

// The store of a space that has a copy on this device; undefined when it has none. Nothing is made: a copy cleared
// while this was opening it is not brought back as an empty database.
export async function existingStore(user: string, space: string): Promise<OfflineStore | undefined> {
  if (!entryOf(user, space)) return undefined
  try {
    return await storeFor(user, space, false)
  } catch {
    return undefined
  }
}

export const hasCopy = (user: string, space: string) => entryOf(user, space) !== undefined

// Chooses what the space keeps. `null` is nothing: the copy is deleted.
export async function configure(
  user: string,
  space: string,
  cfg: OfflineConfig | null,
): Promise<OfflineStore | undefined> {
  if (cfg === null) {
    await dropCopy(user, space)
    return undefined
  }
  const store = await storeFor(user, space)
  await store.setConfig({ ...DEFAULT_CONFIG, ...cfg })
  await store.refreshRegistry()
  return store
}

export async function dropCopy(user: string, space: string) {
  const k = keyOf(user, space)
  const p = open.get(k)
  open.delete(k)
  if (p) {
    try {
      await (await p).destroy()
      return
    } catch {
      // Not openable: deleted by name below.
    }
  }
  await deleteDb(dbName(user, space))
  dropEntry(user, space)
}

// Signing out: everything this person keeps on the device goes, in every organisation (see clearOwner).
export const clearAccount = (user: string) => clearOwners(user, () => true)

// Offline copies turned off, an organisation left or asking for a verification: the copies of one owner (a person in
// one organisation) go, and no one else's.
export const clearOwner = (owner: string) => clearOwners(owner, (o) => o === owner)

// The person is in these organisations and holds the proof each asks (and the personal home, which asks none): the
// copies of any other go, those of an organisation left, one that asks for a verification or is closed, and the ones
// made before copies were kept per organisation.
export const keepOnlyIn = (user: string, tenants: ReadonlySet<string>) =>
  clearOwners(user, (o) => {
    const t = tenantOfOwner(o)
    return t === null || !tenants.has(t)
  })

// The databases that the registry does not know of go too (it lives in localStorage, which can be cleared apart from
// IndexedDB): those of the person whose name starts as the owner's does, kept when `match` says the owner is not wanted.
async function clearOwners(person: string, match: (owner: string) => boolean) {
  const user = person.split('~')[0]
  const owners = new Set(ownersOf(user).filter(match))
  const names = new Set([...owners].flatMap((o) => spacesOf(o).map((s) => dbName(o, s))))
  if (typeof indexedDB.databases === 'function') {
    try {
      for (const d of await indexedDB.databases()) {
        const name = d.name ?? ''
        if (!name.startsWith(`${DB_PREFIX}:`)) continue
        const owner = decodeURIComponent(name.split(':')[1] ?? '')
        if (isOwnerOf(owner, user) && match(owner)) names.add(name)
      }
    } catch {
      // A browser that cannot list databases: the registry's are deleted.
    }
  }
  for (const [k, p] of [...open]) {
    const owner = k.split('\u0000')[0]
    if (isOwnerOf(owner, user) && match(owner)) {
      open.delete(k)
      // A sync under way is stopped and waited out before its database is deleted.
      await p.then((s) => s.closeAndWait()).catch(() => undefined)
    }
  }
  for (const n of names) await deleteDb(n).catch(() => undefined)
  for (const o of owners) for (const s of spacesOf(o)) dropEntry(o, s)
}

// For tests: forget the open stores (their databases are closed by the caller).
export function forgetOpenStores() {
  open.clear()
}
