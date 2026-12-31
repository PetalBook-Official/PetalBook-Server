# Translating the mail

English | [简体中文](mail-translation.zh-CN.md)

Every word of the mail the server sends is in one file per language,
`internal/mail/locales/<tag>.json`. `en-US.json` is the reference. Administrators
cannot edit these texts; they are built into the server.

## Adding a language

1. Copy `en-US.json` to `<tag>.json` (a full BCP 47 tag, such as `de-DE`) and translate the values.
2. Add the language to the locale registry, which is in PetalBook-Core
   (`engine/locale/locale.go`, the `registry` list): an entry
   `{Tag: "de-DE", Name: "Deutsch", English: "German", Offered: true}` with no `ContentOf`.
   Then update Core in the server's `go.mod`.
3. Run `go test ./internal/mail/`. It names every key that is missing or wrong.

`zh-TW.json` is not translated: `make zh-tw` writes it from `zh-CN.json` (word
list: `web/dev/zhTw/words.txt` in Core). No Go code of the mail changes. A tag without texts of its own (such as `en-GB`)
has `ContentOf` in the registry instead and needs no file.

## The file

Nested groups, mostly one per kind of message: `subject`, `title`, `preheader`,
`paragraph` (then `paragraph2` …), `button`, `footer`. A key with another name,
such as `paragraphRegister`, is the text of one case. `common` holds texts used by
several kinds, and `format` how dates, numbers and lists are written.

Translate the values only. **Do not change** keys, group names, `"plural"` and
its value, or the names inside braces.

## Variables

`{site}`, `{name}`, `{code}` and the like are filled in when the message is made.
Keep every variable of the English text, spelled the same; you may move it. A
text cannot hold a brace otherwise. Some variables are other texts of the file:

| Variable | Is the text of |
|---|---|
| `{linkOnce}` | `common.linkOnce` |
| `{ignore}` | `common.ignore` |
| `{account}` | `common.account`, or the username alone |
| `{inviter}` | `common.inviter` or `common.inviterNamed` |

Put between them what your language puts between sentences (a space in English,
nothing in Chinese).

`{site}` is an address, and `{name}`, `{username}`, `{org}`, `{title}` and
`{provider}` are what people typed: they are not translated. Neither is the
product name PetalBook, nor a key or a placeholder.

Two rules for safety: `invite_code` must name neither who invites nor the
organization, and an invitation's `subject` and `title` may name the sender by
username only. Do not add names to them.

## Plurals

A text that depends on a number is written once per category:

```json
"linkOnce": {
  "plural": "hours",
  "one": "The link works once, for {hours} hour.",
  "other": "The link works once, for {hours} hours."
}
```

Give exactly the [CLDR categories](https://www.unicode.org/cldr/charts/latest/supplemental/language_plural_rules.html)
your language uses for whole numbers: English `one` and `other`; Chinese only
`other` (a plain text will do); Russian `one`, `few`, `many`; Arabic `zero`,
`one`, `two`, `few`, `many`, `other`. The server takes the rules from
`golang.org/x/text`, whose tables can be older than the newest chart (French has
`one` and `other` there). The test says which categories are wanted. A text that
is not a plural in English may be one in your language, by any number it holds
(`{count}`, `{days}`, `{hours}`, `{minutes}`, `{percent}`, `{seconds}`).

## Dates, numbers and sizes

- `format.weekdays` and `format.weekdaysShort`: seven names, Sunday first.
- `format.months` and `format.monthsShort`: twelve names.
- `format.codeTime`, `format.deletionTime`, `format.reminderTime`: a layout made of
  `{year}`, `{month}` (number), `{month2}` (two digits), `{monthName}`,
  `{monthShort}`, `{day}`, `{day2}`, `{weekday}`, `{weekdayShort}`, `{hour}`,
  `{minute}`. Use the ones your language needs. `codeTime` and `deletionTime`
  are in UTC and should say so.
- `format.decimal`, `format.sizeUnits` (from bytes to PiB) and `format.size`.
- `format.colon` joins a link's words and its address in the plain-text part.
