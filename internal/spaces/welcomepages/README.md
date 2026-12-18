# Built-in welcome pages

The ten welcome pages in each of `en-US/` and `zh-CN/`, embedded in the binary.
`POST /api/admin/welcome/builtin` makes a space from them in one step.

These files are copies of the `welcome/` directory of
[PetalBook-Core](https://github.com/PetalBook-Official/PetalBook-Core) and
must be kept in step with it: when Core's pages change, copy them here
(file names, ids and links unchanged) in the same pull request that bumps the
pinned Core version. `TestBuiltinWelcomePagesAreCoresFiles` compares them with
the Core module's `welcome/` for every language folder the pinned version has,
and skips the ones it names differently.
