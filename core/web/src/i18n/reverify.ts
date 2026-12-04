// The words of the step that asks a person to verify again before a high-risk action, in the language of the page.

import { lang } from './index.ts'
import { reverifyEn } from './reverify/en.ts'
import { reverifyZhCN } from './reverify/zh-CN.ts'
import type { ReverifyMessages } from './reverifyTypes.ts'

export type { ReverifyMessages }
export const tr: ReverifyMessages = lang === 'en' ? reverifyEn : reverifyZhCN
