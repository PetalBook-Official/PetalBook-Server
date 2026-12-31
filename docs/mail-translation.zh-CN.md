# 翻译邮件

[English](mail-translation.md) | 简体中文

服务器发出的邮件，全部文字按语言放在一个文件里：`internal/mail/locales/<标签>.json`。
以 `en-US.json` 为准。管理员不能修改这些文字，它们编译在服务器里。

## 增加一种语言

1. 把 `en-US.json` 复制为 `<标签>.json`（完整的 BCP 47 标签，如 `de-DE`），翻译其中的值。
2. 在语言注册表里登记。注册表在 PetalBook-Core 中（`engine/locale/locale.go` 的
   `registry` 列表）：增加一项
   `{Tag: "de-DE", Name: "Deutsch", English: "German", Offered: true}`，不填 `ContentOf`。
   然后更新服务器 `go.mod` 里的 Core 版本。
3. 运行 `go test ./internal/mail/`。缺少或写错的键会逐一列出。

`zh-TW.json` 不用翻译：`make zh-tw` 根据 `zh-CN.json` 生成（词表在 Core 的
`web/dev/zhTw/words.txt`）。邮件部分的 Go 代码不用改。没有自己文字的标签（如 `en-GB`）在注册表里填
`ContentOf`，不需要文件。

## 文件结构

嵌套的分组，大多每种邮件一组：`subject`（主题）、`title`（标题）、`preheader`
（预览文字）、`paragraph`（以及 `paragraph2` 等）、`button`（按钮）、`footer`（脚注）。
其他名字的键（如 `paragraphRegister`）是某一种情况下的文字。`common` 是多种邮件
共用的文字，`format` 规定日期、数字和列表的写法。

只翻译值。**不要改**键名、组名、`"plural"` 及其值，以及花括号里的名字。

## 变量

`{site}`、`{name}`、`{code}` 等在生成邮件时填入。英文里的每个变量都要保留，拼写
不变，位置可以调整。文字里不能另外出现花括号。有些变量是文件里的另一段文字：

| 变量 | 对应的文字 |
|---|---|
| `{linkOnce}` | `common.linkOnce` |
| `{ignore}` | `common.ignore` |
| `{account}` | `common.account`，或只有用户名 |
| `{inviter}` | `common.inviter` 或 `common.inviterNamed` |

它们与前后文字之间按本语言的句子间隔书写（英文加空格，中文不加）。

`{site}` 是网址，`{name}`、`{username}`、`{org}`、`{title}`、`{provider}` 是用户输入的
内容，都不翻译。产品名 PetalBook、键名和占位符也不翻译。

两条安全规则：`invite_code` 不得写出邀请人或组织的名字；邀请邮件的 `subject` 和
`title` 只能用用户名称呼发起人。不要在这些地方添加名字。

## 复数

随数字变化的文字，按类别分别写：

```json
"linkOnce": {
  "plural": "hours",
  "one": "The link works once, for {hours} hour.",
  "other": "The link works once, for {hours} hours."
}
```

按本语言对整数使用的 [CLDR 类别](https://www.unicode.org/cldr/charts/latest/supplemental/language_plural_rules.html)
填写，不多不少：英语是 `one` 和 `other`；中文只有 `other`（直接写一段文字即可）；
俄语是 `one`、`few`、`many`；阿拉伯语是 `zero`、`one`、`two`、`few`、`many`、
`other`。服务器的规则来自 `golang.org/x/text`，其数据可能比最新的表旧（其中法语
只有 `one` 和 `other`）。需要哪些类别，测试会说明。英文里不分复数的文字，本语言
需要时也可以按它含有的任一数字分复数（`{count}`、`{days}`、`{hours}`、
`{minutes}`、`{percent}`、`{seconds}`）。

## 日期、数字和大小

- `format.weekdays`、`format.weekdaysShort`：七个星期名称，星期日在前。
- `format.months`、`format.monthsShort`：十二个月份名称。
- `format.codeTime`、`format.deletionTime`、`format.reminderTime`：时间的排列方式，可用
  `{year}`、`{month}`（数字）、`{month2}`（两位）、`{monthName}`、`{monthShort}`、
  `{day}`、`{day2}`、`{weekday}`、`{weekdayShort}`、`{hour}`、`{minute}`，按本语言需要
  选用。`codeTime` 和 `deletionTime` 是 UTC 时间，应当注明。
- `format.decimal`（小数点）、`format.sizeUnits`（从字节到 PiB）、`format.size`。
- `format.colon` 是纯文本部分里链接说明与网址之间的冒号。
