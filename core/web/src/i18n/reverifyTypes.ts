// The shape of the words of the re-verification step (see reverify/): the Chinese ones with their literals widened,
// so the English file must have exactly the same keys.

import type { reverifyZhCN } from './reverify/zh-CN.ts'
import type { Widen } from './types.ts'

export type ReverifyMessages = Widen<typeof reverifyZhCN>
