import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { rememberUser } from '@/api/client'
import { adoptCurrentTenantId } from '@/lib/currentTenant'
import { DEFAULT_CONFIG } from './store'
import { clearAccount, clearOwner, configure, existingStore, hasCopy, keepOnlyIn } from './manager'
import { currentOwner, offlineAllowedIn, ownerFor, ownerOf, setOfflineAllowed, tenantOfOwner } from './owner'
import { pollOnce } from './poller'
import { readOffline } from './reader'
import { dbName, ownersOf } from './registry'
import { make, network, S, type Net } from './testkit'

// The copies on the device are kept per organization: what one organization's pages stored is never read or synced
// under another, and an organization that is left, or asks for a verification, keeps none.

let net: Net
beforeEach(() => {
  net = network()
})
afterEach(() => {
  net.restore()
  setOfflineAllowed(undefined)
  adoptCurrentTenantId(null)
})

const A = ownerOf('u1', 'TENANTA')
const B = ownerOf('u1', 'TENANTB')
const HOME = ownerOf('u1', '0000000000')
const dbs = async () =>
  (await indexedDB.databases()).map((d) => d.name).filter((n): n is string => !!n && n.startsWith('petalbook-offline'))

describe('an owner of copies', () => {
  it('is a person in an organization, and the person alone in single-user mode', () => {
    expect(ownerOf('u1', 'T')).toBe('u1~T')
    expect(ownerOf('u1', null)).toBe('u1')
    expect(tenantOfOwner('u1~T')).toBe('T')
    expect(tenantOfOwner('u1')).toBeNull()
    expect(ownersOf('u1')).toEqual([])
  })

  it('keeps one organization’s copy apart from another’s, for the same space id and the same person', async () => {
    await make('', '甲')
    await configure(A, 'default', DEFAULT_CONFIG)
    expect(hasCopy(A, 'default')).toBe(true)
    expect(hasCopy(B, 'default')).toBe(false)
    expect(await existingStore(B, 'default')).toBeUndefined()
    await configure(B, 'default', { ...DEFAULT_CONFIG, mode: 'text' })
    expect((await (await existingStore(A, 'default'))!.config())!.mode).toBe('catalog')
    expect((await (await existingStore(B, 'default'))!.config())!.mode).toBe('text')
    expect(ownersOf('u1').sort()).toEqual([A, B])
    expect(await dbs()).toEqual([dbName(A, 'default'), dbName(B, 'default')].sort())
  })

  it('is the only one whose copy answers a read, and a sync asks about its spaces only', async () => {
    const page = await make('', '甲')
    await configure(A, 'default', DEFAULT_CONFIG)
    await pollOnce(A)
    expect(await readOffline(A, '/spaces/default/pages')).toMatchObject({ items: [{ id: page.id }] })
    // Another organization's reading finds no copy, whatever the network says.
    expect(await readOffline(B, '/spaces/default/pages')).toBeUndefined()
    const before = net.count(/sync\/heads/)
    await pollOnce(B)
    expect(net.count(/sync\/heads/)).toBe(before)
    await pollOnce(A)
    expect(net.count(/sync\/heads/)).toBe(before + 1)
  })
})

describe('what is deleted, and what is not', () => {
  beforeEach(async () => {
    await S().createPage({ folder: '', meta: { title: 'x' }, body: 'x\n' })
    for (const o of [A, B, HOME, 'u1', ownerOf('u2', 'TENANTA')]) await configure(o, 'default', DEFAULT_CONFIG)
  })

  it('clearing one owner leaves the same person’s others and everyone else’s', async () => {
    await clearOwner(A)
    expect(ownersOf('u1').sort()).toEqual(['u1', B, HOME].sort())
    expect(hasCopy(ownerOf('u2', 'TENANTA'), 'default')).toBe(true)
    expect(await dbs()).not.toContain(dbName(A, 'default'))
  })

  it('signing out clears every organization of the person, and no one else', async () => {
    await clearAccount('u1')
    expect(ownersOf('u1')).toEqual([])
    expect(ownersOf('u2')).toEqual([ownerOf('u2', 'TENANTA')])
    expect(await dbs()).toEqual([dbName(ownerOf('u2', 'TENANTA'), 'default')])
  })

  it('an organization left or one that asks for a verification keeps no copy; so does what had no organization', async () => {
    await keepOnlyIn('u1', new Set(['0000000000', 'TENANTA']))
    expect(ownersOf('u1').sort()).toEqual([A, HOME].sort())
    expect(hasCopy(ownerOf('u2', 'TENANTA'), 'default')).toBe(true)
    // Nothing is allowed (a session for one organization only): nothing of it is touched here, the caller does not ask.
    await keepOnlyIn('u1', new Set())
    expect(ownersOf('u1')).toEqual([])
  })

  it('the databases the registry has lost go with their owner', async () => {
    localStorage.clear()
    await clearOwner(B)
    expect(await dbs()).not.toContain(dbName(B, 'default'))
    expect(await dbs()).toContain(dbName(A, 'default'))
  })
})

describe('the organization the tab is in', () => {
  it('owns what the tab reads and stores: the current one, and none where copies are not kept', () => {
    rememberUser('u1')
    adoptCurrentTenantId('TENANTA')
    expect(currentOwner()).toBe(A)
    expect(ownerFor('u1')).toBe(A)
    setOfflineAllowed(new Set(['TENANTB']))
    expect(offlineAllowedIn('TENANTA')).toBe(false)
    expect(currentOwner()).toBeNull()
    expect(ownerFor('u1')).toBeUndefined()
    adoptCurrentTenantId('TENANTB')
    expect(currentOwner()).toBe(B)
    // A session that stores nothing: no organization is allowed.
    setOfflineAllowed(new Set())
    expect(currentOwner()).toBeNull()
    expect(ownerFor(undefined)).toBeUndefined()
  })

  it('answers nothing from the device where copies are not kept, though the network is down', async () => {
    await make('', '甲')
    rememberUser('u1')
    adoptCurrentTenantId('TENANTA')
    await configure(A, 'default', DEFAULT_CONFIG)
    await pollOnce(A)
    net.down()
    setOfflineAllowed(new Set())
    await expect(S().tree()).rejects.toMatchObject({ code: 'network' })
    setOfflineAllowed(undefined)
    expect((await S().tree()).folders.length).toBeGreaterThan(0)
  })
})
