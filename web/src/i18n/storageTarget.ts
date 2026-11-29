// The words of an organisation's storage target, in the language of the page. Imported only by the administration,
// which loads on demand.

import { lang } from './index.ts'
import { storageTargetEn } from './storageTarget/en.ts'
import { storageTargetZhCN } from './storageTarget/zh-CN.ts'
import type { StorageTargetMessages } from './storageTargetTypes.ts'

export type { StorageTargetMessages }
export const tst: StorageTargetMessages = lang === 'en' ? storageTargetEn : storageTargetZhCN
