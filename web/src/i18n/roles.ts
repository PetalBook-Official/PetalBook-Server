// The words of custom roles, in the language of the page: the console's Roles page and role editor, the roles of a
// person and of a group, and the role picker of a space's members.

import { rolesEn } from './roles/en.ts'
import { rolesZhCN } from './roles/zh-CN.ts'
import type { RolesMessages } from './rolesTypes.ts'
import { lang } from './index.ts'

export type { RolesMessages }
export const tr: RolesMessages = lang === 'en' ? rolesEn : rolesZhCN
