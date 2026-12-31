package spaces

import "strings"

const accountTitleZhCN = "你的 PetalBook 账号数据"

var accountReadmeZhCN = strings.Join([]string{
	"中文",
	"----",
	"此压缩包包含服务器保存的与你的账号有关的数据，不包含密码、令牌的值、通行密钥的密钥或会话编号。",
	"  account.json        你的个人资料、邮箱地址（及是否已验证）、语言、已关联的登录方式",
	"                      （提供方、你在该提供方的账号名称，以及提供方识别你所用的编号 subject id；绝不含令牌）、",
	"                      通行密钥的名称和日期，以及 API 令牌的名称、权限和日期。",
	"  memberships.json    你所属的组织及你的角色和所在的群组，以及你能访问的空间及你在其中的角色。",
	"                      你拥有的空间会被标出，并附有在应用中导出该空间的地址：把它接在你访问 PetalBook 所用的网址之后",
	"                      （例如 https://notes.example.com + /settings/import?space=ID#space-export-title）。",
	"                      申请时你这次登录还没有进入过的组织（要求用其单点登录的组织，或已停用的组织）只列出网址标识（slug），并标明 \"included\": false 及原因；",
	"                      其数据、群组、空间和通知都不在其中：请先登录该组织，再重新申请账号数据，即可包含它。你收到的尚未处理的空间邀请也会列出。",
	"  notifications.json  你的通知。",
	"  todos.json          你的待办及其提醒。位于你已无权阅读的页面上的待办标为 lost，不含空间和页面。",
	"  blocks.json         你屏蔽的人及屏蔽日期。此处不会说明是否有人屏蔽了你。",
	"  sign-ins.json       你本人最近 90 天的登录和安全记录：时间、方式、地址、浏览器和结果，以及你当前仍有效的会话。不含他人的记录。",
	"空间的内容不在此压缩包中，请逐个导出：打开该空间的设置，进入“常规”，使用“导出空间”。",
	"时间均为 UTC，格式为 RFC 3339。",
}, "\n")
