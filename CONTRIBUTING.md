# Contributing

English | [简体中文](CONTRIBUTING.zh-CN.md)

## Before you push

```bash
make hooks   # once per clone
make check
```

`make hooks` turns on `.githooks/pre-commit`: on commit it runs `gofmt -w` on the staged Go
files and stages the result (a file that is staged in part is only checked, never rewritten).

`make check` runs everything a pull request must pass: gofmt, a clean `go mod tidy`,
`go vet`, the Go tests on SQLite with `-race`, govulncheck, actionlint on the workflow
files, and a secret scan (gitleaks) of the whole git history. It needs no PostgreSQL,
root, Docker or Node.js. The web app's checks and tests run in Core's repository (see
"Core" below). The parts run side by side (`scripts/lanes.sh`); each target's output is
printed whole when it ends, and a table of how long each target took closes the run.

Before a risky change (storage, file names, build, release), run the full set:

```bash
make check-full
```

That adds the PostgreSQL tests (only the packages that use the state database; needs `initdb`, `pg_ctl`
and `psql`), the tests on a case-folding tmpfs (Linux only, kernel 6.13 or newer; CI uses an ext4 image
instead), a cross-compile for two platforms (a release builds them all), `make release` with `make
test-release` (the tests of the embedded web app, its Core version stamp included), and Core's contract
tests (accounts mode runs on SQLite and on PostgreSQL, `make contract-postgres`). It needs Node.js and,
the first time, the network (see "Core").

Every check is defined in the `Makefile` only; CI just calls those targets, so what passes locally
passes in CI.

## What runs where

- **Pull request:** three jobs. `lint` (`make lint`: gofmt, `go mod tidy`, `go vet`, actionlint,
  govulncheck, and a gitleaks scan of the pull request's commits) always runs; `go` (`make test`, all the Go
  tests with `-race`, in three groups, and `make contract`, the contract tests on SQLite) and `postgres`
  (below) only when a change is not documentation only.
- **Push to main:** those, plus `compat` and `release`; `postgres` always runs. `postgres`
  (`make test-postgres`, the PostgreSQL half of the packages that use the state database, in the same
  three groups as `go`, then the contract tests on PostgreSQL, `make contract-postgres`; those on SQLite
  run in `go`), `compat` (the tests on a case-folding file system, and the cross-compile), and `release`
  (the single-binary build `make release` with `make test-release`, and the image build).
- **Release** (a `v*` tag is pushed): the tag must be on main with a passing ci run; `make check-go`
  runs again on Linux amd64, Linux arm64 and macOS; binaries for four platforms and a signed, attested
  multi-arch image are built; the release is a draft until the very last step.

## Core

The engine, the client layer and the web app are
[PetalBook-Core](https://github.com/PetalBook-Official/PetalBook-Core) (module `petalbook.app/core`).
That domain does not serve `go-import` yet, so `go.mod` fetches the module by its GitHub path with a
`replace`; both lines name the same version:

```
require petalbook.app/core <version>
replace petalbook.app/core => github.com/PetalBook-Official/PetalBook-Core <version>
```

- **Bumping:** `make core-bump V=v0.2.0` changes both lines and runs `go mod tidy`. main pins Core's
  tags only; while both sides are in review a server pull request may pin a Core pull request's
  pseudo-version, and moves to a tag before it merges.
- **Core's files:** the Go code takes Core from the module cache. The targets that need its other files
  (the web app that `make release` builds, the contract suite that `make contract` runs) use a writable
  copy of the same version: `make core-tree` copies it to `.core/<version>` (ignored by git), and
  `make core-web` runs `npm ci` there and builds the web app. The Go tests that read Core's files
  (`internal/coretree`) read the module cache, and only read.
- **Regenerating Core's files:** `-update-registries` and `-update-codes` write files of Core, so they
  need `PETALBOOK_CORE_DIR` set to a checkout of Core (an absolute path), and the change goes to Core as
  a pull request. Recording the contract shapes is the same:
  `PETALBOOK_RECORD=1 make contract CORE_DIR=/abs/path/of/PetalBook-Core`.
- **Changing both together:** write an uncommitted `go.work` at the server's root (git ignores it), with
  an absolute path, since worktrees sit at different depths. Do not `use` Core: that fails with
  "workspace module is replaced".

  ```
  go 1.27
  use .
  replace petalbook.app/core => /abs/path/of/PetalBook-Core
  ```

  The `Makefile` sets `GOWORK=off`; a value on the command line wins, so run:

  ```bash
  make check GOWORK=$PWD/go.work CORE_DIR=/abs/path/of/PetalBook-Core
  ```

  Core's version is then `(devel)`, and `CORE_DIR` defaults to the checkout the `go.work` names;
  `make release` stamps the web app `(devel)`, and a binary built that way does not check the stamp.
  `tidy-check` always runs with `GOWORK=off`.
- **The stamp:** `make release` writes the Core version the web app was built from into
  `internal/webdist/dist/.core-version`. When that is not the Core version the binary was built against
  (`debug.ReadBuildInfo`), the server serves the API only and logs why. After a Core bump, run
  `make release` again.

## Secret scan

`make secrets` scans the git history with a pinned gitleaks and redacts its output. The made-up keys that
tests hold on purpose are listed in `.gitleaks.toml`, each for one rule and one file; when a new test needs
one, first see whether it can be written so that it does not look like a key, and only then add an entry.

## Test size and speed

A test that changes a package variable cannot run in parallel; the others that
share nothing use `t.Parallel()`, but those that measure time or memory (`timed`, `bounded`) stay serial.
Do not wait in real time: use a short, configurable interval (for example `spaces.Options.CloseWait`), and no
`time.Sleep` that bets on a duration. Core's full-size stress tests (`make test-fullsize`) and the web
app's tests run in Core's repository.

`make test` is all the Go tests; `make check-go` adds gofmt, `go mod tidy` and `go vet`, and is what a
release runs on each platform.

## Branches and merging

`main` is protected. Every change goes through a pull request, and the one
required check is `ci`, which gathers all the jobs above (a skipped job is not
a failure).

## Changing the database

`internal/store/schema.sql` is what a new state database is made from. Until the first release, edit it
and run `make schema-sample`, then commit what that writes to `internal/store/upgrade/samples`; a test
fails until it is done. After a merge conflict in those files, run it again. From the first release on, a
change of the schema needs a step in `internal/store/upgrade` instead, and the tests say what is missing
([docs/design/database.md](docs/design/database.md), 5.6).

A release from `v1` on needs the hash of its schema in `upgrade.Released`; the release's tests fail
without it and print the hash.

## Dependency upgrades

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

## Versioning

SemVer tags: `vX.Y.Z`, and `vX.Y.Z-rc.N` for pre-releases. The project is 0.x:
the storage format and the API may still change, so minor versions do not
promise compatibility.
