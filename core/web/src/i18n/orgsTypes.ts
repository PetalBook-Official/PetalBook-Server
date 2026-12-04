// The shape of the words about joining, leaving and making organizations (see orgs/): the Chinese ones with their
// literals widened, so the English file must have exactly the same keys.

import type { orgsZhCN } from './orgs/zh-CN.ts'
import type { Widen } from './types.ts'

export type OrgsMessages = Widen<typeof orgsZhCN>
