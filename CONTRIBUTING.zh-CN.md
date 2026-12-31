# 参与开发

[English](CONTRIBUTING.md) | 简体中文

## 推送之前

```bash
make hooks   # 只需一次
make check
```

`make hooks` 打开 `.githooks/pre-commit`：提交时对暂存的 Go 文件跑 `gofmt -w`，
并把结果重新暂存（只暂存了一部分的文件只检查，不改写）。

`make check` 跑拉取请求（PR）会跑的全部检查：gofmt、`go mod tidy` 是否干净、`go vet`、
SQLite 上的 Go 测试（含 `-race`）、govulncheck、工作流文件的 actionlint，
以及对整个 git 历史的密钥扫描（gitleaks）。不需要 PostgreSQL、root、Docker 或 Node.js。
网页端的检查和测试在 Core 的仓库里跑（见下文「Core」）。
各部分并行跑（`scripts/lanes.sh`），每个目标的输出在它结束时整段打印，最后有一张每个目标耗时的表。

改动存储、文件名处理、构建或发布流程之前，再跑一遍完整的：

```bash
make check-full
```

它在 `check` 之外还有 PostgreSQL 测试（只跑用到状态数据库的包；需要 `initdb`、`pg_ctl`、`psql`）、
大小写折叠的 tmpfs 上的测试（只在 Linux 上，内核 6.13 以上；CI 用 ext4 镜像代替）、两个平台的交叉编译（发布时才构建全部平台）、
`make release` 和 `make test-release`（内置网页端的测试，包括它的 Core 版本戳），以及 Core 的契约测试
（SQLite 和 PostgreSQL 各跑一遍账号模式，`make contract-postgres`）。需要 Node.js，第一次还需要联网（见「Core」）。

每一项检查都只定义在 `Makefile` 里，CI 只是调用这些目标，所以本地通过的，CI 上也通过。

## 什么在哪里跑

- **拉取请求：** 三个任务。`lint`（`make lint`：gofmt、`go mod tidy`、`go vet`、
  actionlint、govulncheck，以及对这个 PR 的提交做 gitleaks 扫描）总是跑；`go`（`make test`，全部 Go
  测试，带 `-race`，分三组，再加 SQLite 上的契约测试 `make contract`）和 `postgres`（见下）只在改了文档以外的文件时跑。
- **合并到 main：** 以上几个，再加 `compat` 和 `release`；`postgres` 总是跑。`postgres`（`make test-postgres`，只跑用到状态数据库的包的 PostgreSQL 那一半，和 `go` 一样分三组，
  再加 PostgreSQL 上的契约测试 `make contract-postgres`；SQLite 上的 `make contract` 在 `go` 里跑）、`compat`（大小写折叠的文件系统上的测试，
  以及交叉编译）、`release`（`make release` 单文件构建和 `make test-release`，加容器镜像构建）。
- **发布**（推送 `v*` 标签）：标签必须在 main 上，且 ci 在该提交上已通过；
  然后在 Linux amd64、arm64 和 macOS 上再跑 `make check-go`，构建四个平台的二进制和
  多架构镜像（签名并带来源证明），最后才公开草稿发布。

## Core

引擎、客户端层和网页端是 [PetalBook-Core](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/README.zh-CN.md)
（模块 `petalbook.app/core`）。这个域名还不提供 `go-import`，所以 `go.mod` 用 `replace` 从 GitHub 的路径取它，
两行写的是同一个版本：

```
require petalbook.app/core <version>
replace petalbook.app/core => github.com/PetalBook-Official/PetalBook-Core <version>
```

- **换版本：** `make core-bump V=v0.2.0`（同时改两行并 `go mod tidy`）。main 上只固定 Core 的标签；
  两边一起评审时，服务端的 PR 可以先固定 Core PR 的伪版本，合并前换成标签。
- **Core 的文件：** Go 代码从模块缓存里取 Core。需要它其他文件的目标（`make release` 构建的网页端、
  `make contract` 跑的契约测试）用同一版本的可写副本：`make core-tree` 把它复制到 `.core/<version>`（git 忽略它），
  `make core-web` 在那里 `npm ci` 并构建网页端。读 Core 文件的 Go 测试（`internal/coretree`）直接读模块缓存，只读不写。
- **重新生成 Core 的文件：** `-update-registries`、`-update-codes` 写的是 Core 的文件，
  所以要用 `PETALBOOK_CORE_DIR` 指向一个 Core 的检出（绝对路径），然后在 Core 里提 PR。录制契约测试的
  形状也一样：`PETALBOOK_RECORD=1 make contract CORE_DIR=/abs/path/of/PetalBook-Core`。
- **同时改 Core 和服务端：** 在服务端根目录写一个不提交的 `go.work`（git 忽略它），
  用绝对路径（各个工作树深浅不一）。不要 `use` Core，那会报「workspace module is replaced」：

  ```
  go 1.27
  use .
  replace petalbook.app/core => /abs/path/of/PetalBook-Core
  ```

  `Makefile` 默认 `GOWORK=off`，命令行上的值优先，所以这样跑：

  ```bash
  make check GOWORK=$PWD/go.work CORE_DIR=/abs/path/of/PetalBook-Core
  ```

  这时 Core 的版本是 `(devel)`，`CORE_DIR` 默认就是 `go.work` 指向的检出；`make release` 打的版本戳也是
  `(devel)`，服务端对这样构建的程序不检查版本戳。`tidy-check` 总是在 `GOWORK=off` 下跑。
- **版本戳：** `make release` 在 `internal/webdist/dist/.core-version` 写下网页端所用的 Core 版本。
  服务端启动时，如果它和程序编译时用的 Core 版本（`debug.ReadBuildInfo`）不同，就不提供网页端，只提供 API，
  并在日志里写明原因。换了 Core 版本后重新 `make release`。

## 密钥扫描

`make secrets` 用固定版本的 gitleaks 扫描 git 历史，输出已遮蔽。测试里故意放的假密钥写在
`.gitleaks.toml` 里，每条只对应一条规则和一个文件；新增这类测试数据时，先想想能不能写得不像密钥，
不行再往那里加一条。

## 测试的规模与速度

会修改包级变量的测试不能并行；其余独立的测试用 `t.Parallel()`，
但测耗时或内存的（`timed`、`bounded`）要保持串行。等待不要用真实时间：用可配置的短间隔
（例如 `spaces.Options.CloseWait`），不要用 `time.Sleep` 去赌。
Core 里的全尺寸压力测试（`make test-fullsize`）和网页端测试在 Core 的仓库里跑。

`make test` 跑全部 Go 测试；`make check-go` 在此之上加 gofmt、`go mod tidy` 和 `go vet`，
发布时在每个平台上跑的就是它。

## 分支与合并

main 受保护：所有改动都通过拉取请求进入，唯一必需的检查是 `ci`
（它汇总上面所有任务，被跳过的任务不算失败）。

## 改动数据库

`internal/store/schema.sql` 是新建状态库所用的结构。第一个正式版本之前，直接改它，再运行 `make schema-sample`，
并提交它写入 `internal/store/upgrade/samples` 的文件；没有做这一步，测试会失败。这些文件有合并冲突时，再运行一次。
从第一个正式版本起，改动结构必须改为在 `internal/store/upgrade` 里加一个步骤，测试会说明缺少什么
（[docs/design/database.md](docs/design/database.md) 5.6）。

从 `v1` 起，每次发布都要在 `upgrade.Released` 里有它的结构的哈希值；没有时，发布的测试会失败，并给出这个值。

## 依赖升级

只用发布满 7 天的版本：Go 模块、npm 包和 GitHub Actions 都一样。刚发布的版本
可能被撤回或带着未发现的问题，等一周再用。检查某个版本的发布时间：
`go list -m -json <module>@<version>`（字段 `Time`），`npm view <package> time --json`，
GitHub Actions 看发布页或 `gh release view <tag> --repo <owner/repo>`。
Dependabot 的 `cooldown` 已设为 7 天（安全更新不受冷却影响）；网页端的 npm 依赖由 Core 的仓库升级。
Go 没有这样的设置，手动升级时自己查：`go get` 之前先看 `Time`。Core 本身由
`make core-bump` 手动升级，Dependabot 跳过它。

## 版本

语义化版本，标签形如 `vX.Y.Z`，预发布 `vX.Y.Z-rc.N`。目前是 0.x：
存储格式和 API 仍可能变化，所以次版本号之间不保证兼容。
