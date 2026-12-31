# Ignore any go.work in a parent directory; this module builds on its own.
export GOWORK := off

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
SPACE   ?= ./space

# The cores of this machine, and shares of them for lanes that run side by side
# (scripts/lanes.sh): a lane given SHARE=n uses n cores' worth of Go workers.
NCPU    := $(shell nproc 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null || echo 2)
THIRD   := $(shell n=$(NCPU); echo $$(( (n + 2) / 3 > 2 ? (n + 2) / 3 : 2 )))
QUARTER := $(shell n=$(NCPU); echo $$(( n / 4 > 2 ? n / 4 : 2 )))
ifneq ($(SHARE),)
export GOMAXPROCS := $(SHARE)
endif

.PHONY: build embed-web release test-release test test-live-daily test-postgres test-casefold schema-sample vet run clean \
	core-tree core-deps core-web core-bump contract contract-record-check contract-postgres fmt-check tidy-check actionlint vuln secrets lint \
	hooks check-go check check-full cross-compile zh-tw zh-tw-check

# Core (the engine, the client layer and the web app: module petalbook.app/core)
# is a repository of its own, github.com/PetalBook-Official/PetalBook-Core. The
# Go code takes it from the module cache at the version go.mod pins. What needs
# Core's other files (the web app, the contract suite) takes them from a
# writable copy of the same version in CORE_DIR, made by "make core-tree":
# .core/<version> by default, which git ignores. CORE_DIR may instead name a
# checkout of Core, to change both together (CONTRIBUTING.md, "Core").
CORE_MODULE := petalbook.app/core
CORE_REPO   := github.com/PetalBook-Official/PetalBook-Core
# The version of Core the Go code builds against: the version of the module
# that replaces petalbook.app/core, or (devel) when a go.work replaces it with
# a directory. Each is worked out once, and only by the targets that use it.
# (GOWORK is given to $(shell) by name: make before 4.4 does not export to it.)
CORE_VERSION = $(eval CORE_VERSION := $(shell GOWORK='$(GOWORK)' go list -m -f '{{with .Replace}}{{or .Version "(devel)"}}{{else}}{{.Version}}{{end}}' $(CORE_MODULE)))$(CORE_VERSION)
# The default tree: under a go.work, the checkout it names.
CORE_DIR = $(eval CORE_DIR := $(if $(filter (devel),$(CORE_VERSION)),$(shell GOWORK='$(GOWORK)' go list -m -f '{{.Dir}}' $(CORE_MODULE)),.core/$(CORE_VERSION)))$(CORE_DIR)

# Go binary only, no Node needed: it serves the API, and the web app is run
# with its dev server. "make release" builds the one-program version.
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o petalbook ./cmd/petalbook

# Core's source at CORE_VERSION, as a writable tree in CORE_DIR (see
# scripts/core-tree.sh). A copy in .core/ is used again only when its marker
# names this version and its sum, and is copied again otherwise; a checkout
# of Core outside .core/ is used as it is.
core-tree:
	@bash scripts/core-tree.sh "$(CORE_DIR)"

# The web dependencies of Core's tree, installed when missing or older than
# its lock file (npm writes node_modules/.package-lock.json on every install).
core-deps: core-tree
	@web="$(CORE_DIR)/web"; \
	if [ "$$web/node_modules/.package-lock.json" -nt "$$web/package-lock.json" ]; then exit 0; fi; \
	npm --prefix "$$web" ci

# The web app built from Core's tree, in $(CORE_DIR)/web/dist. A copy of a
# version never changes, so its build is made once (web/dist/.built marks it
# whole; vite empties dist/ when it starts); a checkout is built every time.
# PETALBOOK_WEB_BUILD is the build the interface says it is (docs/api.md of
# Core): the version, or the commit of one without a tag; "dev" for a checkout.
core-web: core-deps
	@web="$(CORE_DIR)/web"; \
	if [ "$(CORE_DIR)" = ".core/$(CORE_VERSION)" ] && [ -f "$$web/dist/.built" ]; then exit 0; fi; \
	build="$$(echo '$(CORE_VERSION)' | sed -E 's/^.*[0-9]{14}-([0-9a-f]{12})$$/\1/')"; \
	PETALBOOK_WEB_BUILD="$$build" npm --prefix "$$web" run build && : > "$$web/dist/.built"

# Pins another version of Core: make core-bump V=v0.2.0. The require and the
# replace always name the same version. A version that does not exist is
# refused, and go.mod and go.sum are left as they were when anything fails
# (scripts/core-bump.sh).
core-bump:
	@bash scripts/core-bump.sh "$(V)"

# The copy of the web app that the server's internal/webdist embeds, with
# dist/.core-version naming the Core it was built from (the server serves it
# only when that is the Core it was built against); git ignores it, and "make
# clean" removes it again. Old files go first so a renamed asset does not
# linger in the binary. A checkout as CORE_DIR is refused unless a go.work
# builds the Go code from it too: its web app is not the pinned version's. An
# unknown version of Core is refused: the stamp would be empty.
embed-web: core-web
	$(if $(CORE_VERSION),,$(error the version of Core the Go code builds against is unknown (go list -m $(CORE_MODULE) gave nothing), so the web app cannot be stamped with it))
	@if [ "$(CORE_VERSION)" != "(devel)" ] && [ "$(CORE_DIR)" != ".core/$(CORE_VERSION)" ]; then \
	  echo "CORE_DIR=$(CORE_DIR) is not Core $(CORE_VERSION), which the Go code builds against: leave CORE_DIR out, or build with the go.work that names it (CONTRIBUTING.md)" >&2; exit 2; fi
	find internal/webdist/dist -mindepth 1 ! -name placeholder.txt -delete
	cp -R "$(CORE_DIR)/web/dist/." internal/webdist/dist/
	rm -f internal/webdist/dist/.built
	printf '%s\n' "$(CORE_VERSION)" > internal/webdist/dist/.core-version

# The single binary with the web app embedded.
release: embed-web
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o petalbook ./cmd/petalbook

# The tests that see the embedded web app, after "make release": the handler
# against the real build, and the stamp against the Core of the build.
# PETALBOOK_TEST_REQUIRE_WEB_APP=1 makes a binary with no web app built in a
# failure here, where a plain go test skips those tests.
test-release:
	PETALBOOK_TEST_REQUIRE_WEB_APP=1 go test -count=1 ./internal/webdist/ ./cmd/...

# go test stops a package after 10 minutes by default; internal/api under the
# race detector is close to that on a busy CI machine, so every run gets 30.
GOTEST_TIMEOUT ?= 30m

# All the Go tests, under the race detector. "make test PKGS=./internal/x" (or
# PKGS in the environment) runs only those. CI's go job splits the packages
# into groups. GOTEST_ARGS in the environment holds more arguments of go test,
# such as -run (scripts/api-group.sh).
PKGS ?= ./cmd/... ./internal/...
# The race detector also turns on checkptr, which checks every unsafe pointer
# conversion. modernc.org/sqlite is C translated to Go and does pointer
# arithmetic on almost every line, so checkptr there took about half the CPU of
# a whole test run. It is turned off for modernc.org packages only: our own code
# keeps checkptr, and memory accesses inside SQLite are still race-checked.
RACEFLAGS := -race -gcflags=modernc.org/...=-d=checkptr=0
test:
	go test $(RACEFLAGS) -timeout $(GOTEST_TIMEOUT) $$GOTEST_ARGS $(PKGS)

# Asks every built-in daily-text provider over the real network (build tag
# live). Not part of check or CI: run it when a built-in provider changes.
test-live-daily:
	go test -tags live -count=1 -run TestLiveProviders -v -timeout 10m ./internal/dailyfetch

# The tests of the packages that use the state database (the ones that import
# internal/store/storetest), run on SQLite and on PostgreSQL in a throwaway
# cluster (needs initdb, pg_ctl and psql on PATH). The other packages never
# read the database, so running them again would prove nothing.
test-postgres:
	bash scripts/test-postgres.sh

# Until the first release, after a change of internal/store/schema.sql: makes the
# samples of the first schema anew (internal/store/upgrade/samples), which the tests
# open and restore, and checks them. After it, a change needs a step instead
# (internal/store/upgrade/upgrade.go), and this refuses.
schema-sample:
	go test -count=1 -run '^TestWriteSamples$$' ./internal/backup -update-samples
	go test -count=1 -run '^(TestTheSchemaHasItsNumber|TestSamplesOpenAndRestore)$$' ./internal/store ./internal/backup

vet:
	go vet ./...

# Serve $(SPACE) on loopback: make run SPACE=~/notes
# The Vite dev server on 5173 proxies to this server, so its origins are allowed.
run: build
	./petalbook serve --space $(SPACE) --allow-origin http://localhost:5173 --allow-origin http://127.0.0.1:5173

# Leaves the copies of Core in .core/ alone (each is one version's and never
# changes); delete that directory to drop them.
clean:
	rm -f petalbook
	find internal/webdist/dist -mindepth 1 ! -name placeholder.txt -delete

# The Traditional Chinese texts (*_zh_tw.go, zh-TW.json) are written from the
# Simplified ones by the tool and word list of Core: after a change of a zh-CN
# text run "make zh-tw" and commit both. zh-tw-check fails when that was
# forgotten; "make contract" runs it, which is where CI has Node. The welcome
# pages are copies of Core's (internal/spaces/welcomepages/README.md).
ZH_TW = node "$(CORE_DIR)/web/dev/zhTw/cli.ts"
zh-tw: core-deps
	$(ZH_TW) cmd internal
zh-tw-check: core-deps
	$(ZH_TW) --check cmd internal

# The web app's API contract tests: Core's suite (scripts/contract.sh of
# CORE_DIR) run against this server's binary, in single-user and accounts
# mode. PETALBOOK_RECORD=1 records the shapes of the answers instead of
# checking them, into CORE_DIR: so record into a checkout of Core
# (PETALBOOK_RECORD=1 make contract CORE_DIR=/abs/path/of/PetalBook-Core),
# whose pull request then carries them.
contract: contract-record-check
	+$(MAKE) --no-print-directory build zh-tw-check
	bash "$(CORE_DIR)/scripts/contract.sh" ./petalbook

# With PETALBOOK_RECORD=1, refuses (before anything is built: it is the one
# prerequisite of contract, which builds in its recipe, so make -j cannot run
# the build beside it) unless CORE_DIR
# is a git checkout of Core outside .core/. A copy in .core/<version> is never
# refreshed, so shapes recorded into it would only be compared with the same
# server's answers again: every later run at that version would pass whatever
# the server says. Without PETALBOOK_RECORD=1 it does nothing.
contract-record-check:
	@if [ "$(PETALBOOK_RECORD)" != 1 ]; then exit 0; fi; \
	dir="$(CORE_DIR)"; \
	real="$$(cd "$$dir" 2>/dev/null && pwd -P || true)"; \
	ok=1; \
	case "/$$dir/:/$$real/" in */.core/*) ok='' ;; esac; \
	if [ -z "$$real" ] || [ ! -e "$$dir/.git" ] || ! grep -qx 'module $(CORE_MODULE)' "$$dir/go.mod" 2>/dev/null; then ok=''; fi; \
	if [ -z "$$ok" ]; then \
	  echo "PETALBOOK_RECORD=1 writes the recorded shapes into CORE_DIR ($$dir), which is not a git checkout of Core outside .core/." >&2; \
	  echo "Clone $(CORE_REPO), record into it with PETALBOOK_RECORD=1 make contract CORE_DIR=/abs/path/of/PetalBook-Core, then open a pull request there." >&2; \
	  exit 2; \
	fi

# The accounts-mode half of the contract tests, with PostgreSQL as the state
# database: a throwaway cluster (needs initdb, pg_ctl and psql on PATH), or the
# server in PETALBOOK_TEST_POSTGRES with a fresh database made for the run.
contract-postgres: build core-deps
	PETALBOOK_CORE_DIR="$(abspath $(CORE_DIR))" bash scripts/contract-postgres.sh ./petalbook

# Every check is defined here and nowhere else: CI only calls these targets,
# so what passes on a laptop is what passes on the runner.
#
#   make check        before every push (the pull request jobs lint and go;
#                     a change to Go also gets make contract in go, and
#                     postgres: make test-postgres and make contract-postgres)
#   make check-full   before a risky change (what main runs after a merge)

# Fails and lists the files that gofmt would change.
fmt-check:
	@out="$$(gofmt -l cmd internal)"; \
	if [ -n "$$out" ]; then echo "not gofmt-formatted:" >&2; echo "$$out" >&2; exit 1; fi

# go.mod and go.sum must already be what "go mod tidy" writes. This compares
# with the index, so stage a deliberate go.mod change before running it. It
# always runs without a go.work, whatever GOWORK says.
tidy-check:
	GOWORK=off go mod tidy
	git diff --exit-code go.mod go.sum

# Lints the workflow files (expressions, job wiring, inputs).
actionlint:
	@command -v shellcheck >/dev/null || echo "warning: shellcheck is not installed, so actionlint does not check the run: scripts; CI does" >&2
	go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12

# Known vulnerabilities in the standard library and in modules the code calls.
# Needs network access to the vulnerability database.
vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...

# Scans the git history for secrets with gitleaks (rules and the few allowed
# test values: .gitleaks.toml). The output is redacted, so a log never shows one.
# The whole history by default; CI passes the commits of the push or pull
# request: make secrets SECRETS_RANGE=main..HEAD
GITLEAKS = github.com/zricethezav/gitleaks/v8@v8.30.1
secrets:
	@range="$(SECRETS_RANGE)"; \
	case "$$range" in 0000000000000000000000000000000000000000..*) range="-1 $${range#*..}";; esac; \
	if [ -n "$$range" ]; then set -- --log-opts="$$range"; else set --; fi; \
	go run $(GITLEAKS) git --no-banner --redact=100 "$$@" .

# Everything that only reads the code: the "lint" job of CI.
lint: fmt-check tidy-check vet actionlint vuln secrets

# Use the hooks in .githooks (gofmt on what is staged).
hooks:
	git config core.hooksPath .githooks

# The Go checks and tests that need nothing but a Go toolchain (SQLite only),
# which is also what a release re-runs on every platform.
check-go: fmt-check tidy-check vet test

# The presubmit: what a pull request must pass, and what to run before
# pushing: "make lint" and "make test" in one run. No PostgreSQL, no root, no
# Docker, no Node. The lanes run side by side (scripts/lanes.sh), each target's
# output comes whole when it ends, and a table of how long each took closes
# the run.
check:
	@MAKE="$(MAKE)" bash scripts/lanes.sh go:$(NCPU)='fmt-check tidy-check vet test' static='vuln actionlint secrets'

# The tests on a case-folding tmpfs, the way macOS and Windows treat file
# names (Linux only, needs a kernel with tmpfs casefold and user namespaces).
test-casefold:
	bash scripts/test-casefold.sh

# The server builds without cgo for every release platform. The web app is not
# embedded here: this only proves the Go code compiles for each target.
# Each target compiles the whole dependency tree again; they are built side by
# side. What differs between targets that matters to Go code is the operating
# system, so by default one target is built per system other than Linux, where
# the tests run; the release workflow builds every release target on tag day.
# Every target: make cross-compile CROSS_TARGETS="linux/amd64 linux/arm64
# darwin/amd64 darwin/arm64 windows/amd64 windows/arm64"
CROSS_TARGETS ?= darwin/arm64 windows/amd64
cross-compile:
	@dir="$$(mktemp -d)"; trap 'rm -rf "$$dir"' EXIT; status=0; pids=; \
	for t in $(CROSS_TARGETS); do \
	  os=$${t%/*}; arch=$${t#*/}; \
	  ( CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -o "$$dir/petalbook-$$os-$$arch" ./cmd/petalbook && echo "== $$t ok" ) & \
	  pids="$$pids $$!"; \
	done; \
	for p in $$pids; do wait $$p || status=1; done; \
	exit $$status

# The postsubmit: everything main runs after a merge. Needs the PostgreSQL
# tools (initdb, pg_ctl, psql), a Linux kernel with tmpfs casefold, and Node.
# Like "check" it runs in lanes: first the checks, PostgreSQL, the
# case-folding file system with the cross-compile, and the build of Core's web
# app side by side, then the release build (which puts the web app into
# internal/webdist, so it must not run beside the Go tests), the tests that see
# it, and the contract tests that use its binary.
check-full:
	@MAKE="$(MAKE)" bash scripts/lanes.sh \
	  go:$(THIRD)='fmt-check tidy-check vet test' static='vuln actionlint secrets' \
	  postgres:$(QUARTER)=test-postgres compat:$(THIRD)='test-casefold cross-compile' core:$(QUARTER)=core-web \
	  -- release='release test-release contract contract-postgres'
