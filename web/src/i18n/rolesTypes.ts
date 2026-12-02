// The shape of the words of custom roles (see roles/): the Chinese ones with their literals widened, so the English
// file must have exactly the same keys.

import type { rolesZhCN } from './roles/zh-CN.ts'
import type { Widen } from './types.ts'

export type RolesMessages = Widen<typeof rolesZhCN>
