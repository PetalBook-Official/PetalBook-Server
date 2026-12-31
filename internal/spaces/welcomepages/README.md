# Built-in welcome pages

The ten welcome pages in each of `en-US/`, `zh-CN/` and `zh-TW/`, embedded in the binary.
`zh-TW/` is written from `zh-CN/` in Core (`node welcome/zh-tw.mjs`).
`POST /api/admin/welcome/builtin` makes a space from them in one step.

These files are copies of the `welcome/` directory of
[PetalBook-Core](https://github.com/PetalBook-Official/PetalBook-Core) and
must be kept in step with it: when Core's pages change, copy them here
(file names, ids and links unchanged) in the same pull request that bumps the
pinned Core version. `TestBuiltinWelcomePagesAreCoresFiles` compares them with
the Core module's `welcome/` for each language folder it has under the same
name. Today that is `zh-CN` only: the pinned Core still names the English
folder `en/`, so `en-US` is logged as not compared. Once Core has `en-US/` the
test fails unless all 30 files match, and a missing folder with no legacy `en/`
to explain it fails too.
