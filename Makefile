# Ignore any go.work in a parent directory; this module builds on its own.
export GOWORK := off

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
SPACE   ?= ./space

# The cores of this machine, and shares of them for lanes that run side by side
# (scripts/lanes.sh): a lane given SHARE=n uses n cores' worth of workers, for Go
# and for the web tests.
NCPU    := $(shell nproc 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null || echo 2)
HALF    := $(shell n=$(NCPU); echo $$(( (n + 1) / 2 )))
THIRD   := $(shell n=$(NCPU); echo $$(( (n + 2) / 3 > 2 ? (n + 2) / 3 : 2 )))
QUARTER := $(shell n=$(NCPU); echo $$(( n / 4 > 2 ? n / 4 : 2 )))
ifneq ($(SHARE),)
export GOMAXPROCS := $(SHARE)
export VITEST_MAX_WORKERS := $(SHARE)
endif

.PHONY: build engine web embed-web release release-engine test test-fullsize test-live-daily test-postgres test-casefold vet run clean \
	contract contract-postgres contract-engine fmt-check tidy-check actionlint vuln secrets lint hooks check-go check-web check check-full \
	cross-compile web-typecheck web-lint web-format-check web-test

# Core (the engine, the client layer and the web app) is the nested module in
# core/, with a Makefile of its own. The targets below that cover Core run its
# targets too ("$(MAKE) $(IN_CORE) target"), so the commands below still check
# everything. $(MAKE) is written out in each recipe line, as is MAKE= for
# scripts/lanes.sh, because that is how make knows a line runs make: "make -n"
# then shows what the sub-make would do, and "-j" shares its job slots.
IN_CORE := --no-print-directory -C core

# Go binary only, no Node needed: it serves the API, and the web app is run
# with its dev server. "make release" builds the one-program version.
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o petalbook ./cmd/petalbook

# The engine (Core's cmd/petalbook-engine), in core/petalbook-engine. It serves
# one local space and has no accounts.
engine:
	$(MAKE) $(IN_CORE) engine

# The built web app, in core/web/dist.
web:
	$(MAKE) $(IN_CORE) web

# The copy of the web app that the server's internal/webdist embeds; git
# ignores it, and "make clean" removes it again. Old files go first so a
# renamed asset does not linger in the binary.
embed-web: web
	find internal/webdist/dist -mindepth 1 ! -name placeholder.txt -delete
	cp -R core/web/dist/. internal/webdist/dist/

# The single binary with the web app embedded.
release: embed-web
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o petalbook ./cmd/petalbook

# The engine with the web app embedded (into Core's own internal/webdist).
release-engine:
	$(MAKE) $(IN_CORE) release-engine

# go test stops a package after 10 minutes by default; internal/api under the
# race detector is close to that on a busy CI machine, so every run gets 30.
GOTEST_TIMEOUT ?= 30m

# All the Go tests, under the race detector: the server's packages (PKGS), then
# Core's (CORE_PKGS, run by Core's Makefile; empty runs none). A few stress and
# model tests use a smaller size there (see raceDetector in Core's engine/index
# and engine/space). CI's go job splits the packages into four groups.
# "make test" runs both; "make test PKGS=./internal/x" (or PKGS in the
# environment) runs only those, and Core's tests only if CORE_PKGS is given too.
ifeq ($(origin PKGS),undefined)
CORE_PKGS ?= ./...
else
CORE_PKGS ?=
endif
PKGS ?= ./cmd/... ./internal/...
# The race detector also turns on checkptr, which checks every unsafe pointer
# conversion. modernc.org/sqlite is C translated to Go and does pointer
# arithmetic on almost every line, so checkptr there took about half the CPU of
# a whole test run. It is turned off for modernc.org packages only: our own code
# keeps checkptr, and memory accesses inside SQLite are still race-checked.
RACEFLAGS := -race -gcflags=modernc.org/...=-d=checkptr=0
test:
	go test $(RACEFLAGS) -timeout $(GOTEST_TIMEOUT) $(PKGS)
	$(if $(strip $(CORE_PKGS)),$(MAKE) $(IN_CORE) test PKGS="$(CORE_PKGS)")

# The full-size stress tests of Core's engine/index and engine/space, which use
# a smaller size under -race (raceDetector). Main runs it in the compat job.
test-fullsize:
	$(MAKE) $(IN_CORE) test-fullsize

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

vet:
	go vet ./...
	$(MAKE) $(IN_CORE) vet

# Serve $(SPACE) on loopback: make run SPACE=~/notes
# The Vite dev server on 5173 proxies to this server, so its origins are allowed.
run: build
	./petalbook serve --space $(SPACE) --allow-origin http://localhost:5173 --allow-origin http://127.0.0.1:5173

clean:
	rm -f petalbook
	find internal/webdist/dist -mindepth 1 ! -name placeholder.txt -delete
	$(MAKE) $(IN_CORE) clean

# The web app's API contract tests (Core's suite, core/scripts/contract.sh),
# which run only against the real server (npm test leaves them out).
# PETALBOOK_RECORD=1 records the shapes of the answers into core/web instead of
# checking them. Installs the web dependencies if missing.
contract: build core/web/node_modules/.package-lock.json
	bash core/scripts/contract.sh ./petalbook

# The accounts-mode half of the contract tests, with PostgreSQL as the state
# database: a throwaway cluster (needs initdb, pg_ctl and psql on PATH), or the
# server in PETALBOOK_TEST_POSTGRES with a fresh database made for the run.
contract-postgres: build core/web/node_modules/.package-lock.json
	bash scripts/contract-postgres.sh ./petalbook

# The single-user half of the contract tests against the engine, which must
# answer as the single-user server does (Core's "make contract").
contract-engine:
	$(MAKE) $(IN_CORE) contract

# Every check is defined here and nowhere else: CI only calls these targets,
# so what passes on a laptop is what passes on the runner.
#
#   make check        before every push (the pull request jobs lint, go, web;
#                     a change to Go also gets postgres: make test-postgres)
#   make check-full   before a risky change (what main runs after a merge)

# The web dependencies, installed only when missing (Core's rule).
core/web/node_modules/.package-lock.json: core/web/package-lock.json
	$(MAKE) $(IN_CORE) web/node_modules/.package-lock.json

# Fails and lists the files that gofmt would change, here and in Core.
fmt-check:
	@out="$$(gofmt -l cmd internal)"; \
	if [ -n "$$out" ]; then echo "not gofmt-formatted:" >&2; echo "$$out" >&2; exit 1; fi
	@$(MAKE) $(IN_CORE) fmt-check

# go.mod and go.sum must already be what "go mod tidy" writes, here and in
# Core. This compares with the index, so stage a deliberate go.mod change
# before running it.
tidy-check:
	go mod tidy
	git diff --exit-code go.mod go.sum
	$(MAKE) $(IN_CORE) tidy-check

# Lints the workflow files (expressions, job wiring, inputs).
actionlint:
	@command -v shellcheck >/dev/null || echo "warning: shellcheck is not installed, so actionlint does not check the run: scripts; CI does" >&2
	go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12

# Known vulnerabilities in the standard library and in modules the code calls.
# Needs network access to the vulnerability database.
vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
	$(MAKE) $(IN_CORE) vuln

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
lint: fmt-check tidy-check vet web-typecheck web-lint web-format-check actionlint vuln secrets

# Use the hooks in .githooks (gofmt, prettier and eslint --fix on what is staged).
hooks:
	git config core.hooksPath .githooks

# The Go checks and tests that need nothing but a Go toolchain (SQLite only),
# which is also what a release re-runs on every platform.
check-go: fmt-check tidy-check vet test

# The web app's typecheck, lint, format check and tests (Core's targets).
web-typecheck web-lint web-format-check web-test check-web:
	$(MAKE) $(IN_CORE) $@

# The presubmit: what a pull request must pass, and what to run before
# pushing: "make lint", "make test" and "make web-test" in one run. No
# PostgreSQL, no root, no Docker. The lanes run side by side (scripts/lanes.sh),
# each target's output comes whole when it ends, and a table of how long each
# took closes the run.
check:
	@MAKE="$(MAKE)" bash scripts/lanes.sh go:$(HALF)='fmt-check tidy-check vet test' web:$(HALF)='web-typecheck web-lint web-format-check web-test' static='vuln actionlint secrets'

# The tests on a case-folding tmpfs, the way macOS and Windows treat file
# names (Linux only, needs a kernel with tmpfs casefold and user namespaces).
test-casefold:
	bash scripts/test-casefold.sh
	$(MAKE) $(IN_CORE) test-casefold

# The server and the engine (Core's cross-compile) build without cgo for every
# release platform. The web app is not embedded here: this only proves the Go
# code compiles for each target.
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
	$(MAKE) $(IN_CORE) cross-compile CROSS_TARGETS="$(CROSS_TARGETS)"

# The postsubmit: everything main runs after a merge. Needs the PostgreSQL
# tools (initdb, pg_ctl, psql) and a Linux kernel with tmpfs casefold. Like
# "check" it runs in lanes: first the checks, PostgreSQL, and the case-folding
# file system with the cross-compile side by side, then the release build (which
# puts the web app into internal/webdist, so it must not run beside the Go tests)
# with the contract tests that use its binary.
check-full:
	@MAKE="$(MAKE)" bash scripts/lanes.sh \
	  go:$(THIRD)='fmt-check tidy-check vet test' web:$(QUARTER)='web-typecheck web-lint web-format-check web-test' static='vuln actionlint secrets' \
	  postgres:$(QUARTER)=test-postgres compat:$(THIRD)='test-casefold cross-compile test-fullsize' \
	  -- release='release release-engine contract contract-postgres contract-engine'
