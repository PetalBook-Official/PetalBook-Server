// The shape of the words of an organisation's storage target (see storageTarget/): the Chinese ones with their
// literals widened, so the English file must have exactly the same keys.

import type { storageTargetZhCN } from './storageTarget/zh-CN.ts'
import type { Widen } from './types.ts'

export type StorageTargetMessages = Widen<typeof storageTargetZhCN>
