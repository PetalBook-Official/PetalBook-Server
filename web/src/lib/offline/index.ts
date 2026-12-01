// The copy of a space on this device (milestone 4.1): a catalogue of its pages and the text of some of them, kept in
// IndexedDB per account and space, brought up to date by asking the server what changed, and read from when the
// server cannot be reached. Reading and searching work offline; writing does not (4.2).

import { setOfflineHooks } from '@/api/client'
import type { Page } from '@/api/types'
import { clearAccount, existingStore } from './manager'
import { currentOwner, ownerIn } from './owner'
import { readOffline } from './reader'
import { isOffline, noteNetworkFailure } from './status'
import { DEFAULT_CAP_BYTES } from './sync'
import { totalBytes } from './registry'
import { pageBytes } from './store'

export { DEFAULT_CAP_BYTES } from './sync'
export { clearAccount, clearOwner, configure, dropCopy, existingStore, hasCopy, keepOnlyIn, storeFor } from './manager'
export { currentOwner, ownerFor, ownerIn, ownerOf, setOfflineAllowed, tenantOfOwner } from './owner'
export {
  onOfflineOff,
  onSynced,
  pollOnce,
  startPolling,
  syncNow,
  isSyncing,
  anySyncing,
  subscribeBusy,
  POLL_MS,
} from './poller'
export { isOffline, useOffline } from './status'
export {
  CopyClosedError,
  DEFAULT_CONFIG,
  RECENT_KEPT,
  type OfflineConfig,
  type OfflineMode,
  type SyncState,
} from './store'

// Registers what the API client needs to answer reads from the device and to delete the copies on sign-out.
export function installOffline() {
  setOfflineHooks({
    // A read is answered from the copy of the organisation it was made for (not the one the tab is in when it fails):
    // no other's copy answers, and none answers where the organisation keeps no copies here.
    read: (path, tenant) => readOffline(ownerIn(tenant), path),
    signedOut: clearAccount,
    answered: noteNetworkFailure,
  })
}
installOffline()

// A page the person opened: it counts among the last opened, and its text is kept at once when the space keeps
// the recent ones and there is room. Nothing happens for a space that has no copy.
export async function noteOpened(space: string, page: Page, now: () => number = Date.now) {
  const owner = currentOwner()
  if (!owner) return
  const store = await existingStore(owner, space)
  if (!store) return
  // Work on the copy that clearing it waits out; a copy cleared meanwhile ends it with CopyClosedError.
  await store.busy(async () => {
    const cfg = await store.config()
    if (!cfg || cfg.mode !== 'text' || !cfg.recent) return
    await store.touchOpened(page.id, now())
    if (isOffline()) return
    const have = (await store.textMetas()).find((m) => m.id === page.id)
    if (have?.rev === page.rev) return
    if (totalBytes() + pageBytes(page) > DEFAULT_CAP_BYTES) return
    await store.putPages([page])
  })
}
