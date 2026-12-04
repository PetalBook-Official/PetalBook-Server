# 参与开发 / Contributing

## 推送之前 / Before you push

```bash
make hooks   # 只需一次 / once per clone
make check
```

`make hooks` 打开 `.githooks/pre-commit`：提交时对暂存的 Go 文件跑 `gofmt -w`，
并把结果重新暂存（只暂存了一部分的文件只检查，不改写）。
`make hooks` turns on `.githooks/pre-commit`: on commit it runs `gofmt -w` on the staged Go
files and stages the result (a file that is staged in part is only checked, never rewritten).

`make check` 跑拉取请求（PR）会跑的全部检查：gofmt、`go mod tidy` 是否干净、`go vet`、
SQLite 上的 Go 测试（含 `-race`）、govulncheck、工作流文件的 actionlint，
以及对整个 git 历史的密钥扫描（gitleaks）。不需要 PostgreSQL、root、Docker 或 Node.js。
各部分并行跑，每个目标的输出在它结束时整段打印，最后有一张每个目标耗时的表。
网页端的检查和测试在 Core 的仓库里跑（见下文「Core」）。

`make check` runs everything a pull request must pass: gofmt, a clean `go mod tidy`,
`go vet`, the Go tests on SQLite with `-race`, govulncheck, actionlint on the workflow
files, and a secret scan (gitleaks) of the whole git history. It needs no PostgreSQL,
root, Docker or Node.js. The web app's checks and tests run in Core's repository (see
"Core" below). The parts run side by side
(`scripts/lanes.sh`); each target's output is printed whole when it ends, and a table of
how long each target took closes the run.

改动存储、文件名处理、构建或发布流程之前，再跑一遍完整的：
Before a risky change (storage, file names, build, release), run the full set:

```bash
make check-full
```

它在 `check` 之外还有 PostgreSQL 测试（只跑用到状态数据库的包；需要 `initdb`、`pg_ctl`、`psql`）、
大小写折叠的 tmpfs 上的测试（只在 Linux 上，内核 6.13 以上；CI 用 ext4 镜像代替）、两个平台的交叉编译（发布时才构建全部平台）、
`make release` 和 `make test-release`（内置网页端的测试，包括它的 Core 版本戳），以及 Core 的契约测试
（SQLite 和 PostgreSQL 各跑一遍账号模式，`make contract-postgres`）。需要 Node.js，第一次还需要联网（见「Core」）。
That adds the PostgreSQL tests (only the packages that use the state database; needs `initdb`, `pg_ctl`
and `psql`), the tests on a case-folding tmpfs (Linux only, kernel 6.13 or newer; CI uses an ext4 image
instead), a cross-compile for two platforms (a release builds them all), `make release` with `make
test-release` (the tests of the embedded web app, its Core version stamp included), and Core's contract
tests (accounts mode runs on SQLite and on PostgreSQL, `make contract-postgres`). It needs Node.js and,
the first time, the network (see "Core").

每一项检查都只定义在 `Makefile` 里，CI 只是调用这些目标，所以本地通过的，CI 上也通过。
Every check is defined in the `Makefile` only; CI just calls those targets.

## 什么在哪里跑 / What runs where

- **拉取请求 / Pull request**：三个任务。`lint`（`make lint`：gofmt、`go mod tidy`、`go vet`、
  actionlint、govulncheck，以及对这个 PR 的提交做 gitleaks 扫描）总是跑；`go`（`make test`，全部 Go
  测试，带 `-race`，分三组，再加 SQLite 上的契约测试 `make contract`）和 `postgres`（见下）只在改了文档以外的文件时跑。
  Three jobs. `lint` (`make lint`: gofmt, `go mod tidy`, `go vet`, actionlint,
  govulncheck, and a gitleaks scan of the pull request's commits) always runs; `go` (`make test`, all the Go
  tests with `-race`, in three groups, and `make contract`, the contract tests on SQLite) and `postgres`
  (below) only when a change is not documentation only.
- **合并到 main / Push to main**：以上几个，再加 `compat` 和 `release`；`postgres` 总是跑。`postgres`（`make test-postgres`，只跑用到状态数据库的包的 PostgreSQL 那一半，和 `go` 一样分三组，
  再加 PostgreSQL 上的契约测试 `make contract-postgres`；SQLite 上的 `make contract` 在 `go` 里跑）、`compat`（大小写折叠的文件系统上的测试，
  以及交叉编译）、`release`（`make release` 单文件构建和 `make test-release`，加容器镜像构建）。
  Those, plus `compat` and `release`; `postgres` always runs. `postgres` (`make test-postgres`, the PostgreSQL half of the packages that use the state database, in the same three groups as `go`,
  then the contract tests on PostgreSQL; those on SQLite run in `go`), `compat` (the tests on a case-folding file system, and the
  cross-compile), and `release` (the single-binary build `make release` with `make test-release`, and the image build).
- **发布 / Release**（推送 `v*` 标签）：标签必须在 main 上，且 ci 在该提交上已通过；
  然后在 Linux amd64、arm64 和 macOS 上再跑 `make check-go`，构建四个平台的二进制和
  多架构镜像（签名并带来源证明），最后才公开草稿发布。
  The tag must be on main with a passing ci run; `make check-go` runs again on
  Linux amd64, Linux arm64 and macOS; binaries and a signed, attested multi-arch
  image are built; the release is a draft until the very last step.

## Core

引擎、客户端层和网页端是 [PetalBook-Core](https://github.com/PetalBook-Official/PetalBook-Core)
（模块 `petalbook.app/core`）。这个域名还不提供 `go-import`，所以 `go.mod` 用 `replace` 从 GitHub 的路径取它，
两行写的是同一个版本：

The engine, the client layer and the web app are
[PetalBook-Core](https://github.com/PetalBook-Official/PetalBook-Core) (module `petalbook.app/core`).
That domain does not serve `go-import` yet, so `go.mod` fetches the module by its GitHub path with a
`replace`; both lines name the same version:

```
require petalbook.app/core <version>
replace petalbook.app/core => github.com/PetalBook-Official/PetalBook-Core <version>
```

- **换版本 / Bumping**：`make core-bump V=v0.2.0`（同时改两行并 `go mod tidy`）。main 上只固定 Core 的标签；
  两边一起评审时，服务端的 PR 可以先固定 Core PR 的伪版本，合并前换成标签。
  `make core-bump V=v0.2.0` changes both lines and runs `go mod tidy`. main pins Core's tags only; while
  both sides are in review a server pull request may pin a Core pull request's pseudo-version, and moves
  to a tag before it merges.
- **Core 的文件 / Core's files**：Go 代码从模块缓存里取 Core。需要它其他文件的目标（`make release` 构建的网页端、
  `make contract` 跑的契约测试）用同一版本的可写副本：`make core-tree` 把它复制到 `.core/<版本>`（git 忽略它），
  `make core-web` 在那里 `npm ci` 并构建网页端。读 Core 文件的 Go 测试（`internal/coretree`）直接读模块缓存，只读不写。
  The Go code takes Core from the module cache. The targets that need its other files (the web app that
  `make release` builds, the contract suite that `make contract` runs) use a writable copy of the same
  version: `make core-tree` copies it to `.core/<version>` (ignored by git), and `make core-web` runs
  `npm ci` there and builds the web app. The Go tests that read Core's files (`internal/coretree`) read the
  module cache, and only read.
- **重新生成 Core 的文件 / Regenerating Core's files**：`-update-registries`、`-update-codes` 写的是 Core 的文件，
  所以要用 `PETALBOOK_CORE_DIR` 指向一个 Core 的检出（绝对路径），然后在 Core 里提 PR。录制契约测试的
  形状也一样：`PETALBOOK_RECORD=1 make contract CORE_DIR=/abs/path/of/PetalBook-Core`。
  `-update-registries` and `-update-codes` write files of Core, so they need `PETALBOOK_CORE_DIR` set to a
  checkout of Core (an absolute path), and the change goes to Core as a pull request. Recording the
  contract shapes is the same: `PETALBOOK_RECORD=1 make contract CORE_DIR=/abs/path/of/PetalBook-Core`.
- **同时改 Core 和服务端 / Changing both together**：在服务端根目录写一个不提交的 `go.work`（git 忽略它），
  用绝对路径（各个工作树深浅不一）。不要 `use` Core，那会报「workspace module is replaced」：
  Write an uncommitted `go.work` at the server's root (git ignores it), with an absolute path, since
  worktrees sit at different depths. Do not `use` Core: that fails with "workspace module is replaced".

  ```
  go 1.27
  use .
  replace petalbook.app/core => /abs/path/of/PetalBook-Core
  ```

  `Makefile` 默认 `GOWORK=off`，命令行上的值优先，所以这样跑：
  The `Makefile` sets `GOWORK=off`; a value on the command line wins, so run:

  ```bash
  make check GOWORK=$PWD/go.work CORE_DIR=/abs/path/of/PetalBook-Core
  ```

  这时 Core 的版本是 `(devel)`，`CORE_DIR` 默认就是 `go.work` 指向的检出；`make release` 打的版本戳也是
  `(devel)`，服务端对这样构建的程序不检查版本戳。`tidy-check` 总是在 `GOWORK=off` 下跑。
  Core's version is then `(devel)`, and `CORE_DIR` defaults to the checkout the `go.work` names;
  `make release` stamps the web app `(devel)`, and a binary built that way does not check the stamp.
  `tidy-check` always runs with `GOWORK=off`.
- **版本戳 / The stamp**：`make release` 在 `internal/webdist/dist/.core-version` 写下网页端所用的 Core 版本。
  服务端启动时，如果它和程序编译时用的 Core 版本（`debug.ReadBuildInfo`）不同，就不提供网页端，只提供 API，
  并在日志里写明原因。换了 Core 版本后重新 `make release`。
  `make release` writes the Core version the web app was built from into
  `internal/webdist/dist/.core-version`. When that is not the Core version the binary was built against
  (`debug.ReadBuildInfo`), the server serves the API only and logs why. After a Core bump, run
  `make release` again.

## 密钥扫描 / Secret scan

`make secrets` 用固定版本的 gitleaks 扫描 git 历史，输出已遮蔽。测试里故意放的假密钥写在
`.gitleaks.toml` 里，每条只对应一条规则和一个文件；新增这类测试数据时，先想想能不能写得不像密钥，
不行再往那里加一条。
`make secrets` scans the git history with a pinned gitleaks and redacts its output. The made-up keys that
tests hold on purpose are listed in `.gitleaks.toml`, each for one rule and one file; when a new test needs
one, first see whether it can be written so that it does not look like a key, and only then add an entry.

## 测试的规模与速度 / Test size and speed

会修改包级变量的测试不能并行；其余独立的测试用 `t.Parallel()`，
但测耗时或内存的（`timed`、`bounded`）要保持串行。等待不要用真实时间：用可配置的短间隔
（例如 `spaces.Options.CloseWait`），不要用 `time.Sleep` 去赌。
Core 里的全尺寸压力测试（`make test-fullsize`）和网页端测试在 Core 的仓库里跑。

A test that changes a package variable cannot run in parallel; the others that
share nothing use `t.Parallel()`, but those that measure time or memory (`timed`, `bounded`) stay serial.
Do not wait in real time: use a short, configurable interval (for example `spaces.Options.CloseWait`), and no
`time.Sleep` that bets on a duration. Core's full-size stress tests (`make test-fullsize`) and the web
app's tests run in Core's repository.

`make test` is all the Go tests; `make check-go` adds gofmt, `go mod tidy` and `go vet`, and is what a
release runs on each platform.

## 分支与合并 / Branches and merging

main 受保护：所有改动都通过拉取请求进入，唯一必需的检查是 `ci`
（它汇总上面所有任务，被跳过的任务不算失败）。
`main` is protected. Every change goes through a pull request, and the one
required check is `ci`, which gathers all the jobs above (a skipped job is not
a failure).

## 依赖升级 / Dependency upgrades

只用发布满 7 天的版本：Go 模块、npm 包和 GitHub Actions 都一样。刚发布的版本
可能被撤回或带着未发现的问题，等一周再用。检查某个版本的发布时间：
`go list -m -json <模块>@<版本>`（字段 `Time`），`npm view <包> time --json`，
GitHub Actions 看发布页或 `gh release view <标签> --repo <所有者/仓库>`。
Dependabot 的 `cooldown` 已设为 7 天（安全更新不受冷却影响）；网页端的 npm 依赖由 Core 的仓库升级。
Go 没有这样的设置，手动升级时自己查：`go get` 之前先看 `Time`。Core 本身由
`make core-bump` 手动升级，Dependabot 跳过它。
Use only versions that have been published for at least seven days, for Go
modules, npm packages and GitHub Actions alike: a fresh release can still be
pulled or carry a problem nobody has found. To check a version's age, use
`go list -m -json <module>@<version>` (the `Time` field), `npm view <package>
time --json`, and for an Action the release page or `gh release view <tag>
--repo <owner/repo>`. Dependabot's `cooldown` is set to seven days (security
updates are not delayed by it); the web app's npm dependencies are upgraded in
Core's repository. Go has no such setting, so check the `Time` before a
`go get`. Core itself is bumped by hand with `make core-bump`; Dependabot
leaves it out.

## 版本 / Versioning

语义化版本，标签形如 `vX.Y.Z`，预发布 `vX.Y.Z-rc.N`。目前是 0.x：
存储格式和 API 仍可能变化，所以次版本号之间不保证兼容。
SemVer tags: `vX.Y.Z`, and `vX.Y.Z-rc.N` for pre-releases. The project is 0.x:
the storage format and the API may still change, so minor versions do not
promise compatibility.
