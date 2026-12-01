// The words of the organizations section of the settings, the dialog of leaving or removing, and accepting an invitation.

import { orgsEn } from './orgs/en.ts'
import { orgsZhCN } from './orgs/zh-CN.ts'
import type { OrgsMessages } from './orgsTypes.ts'
import { lang } from './index.ts'

export type { OrgsMessages }
export const torg: OrgsMessages = lang === 'en' ? orgsEn : orgsZhCN
