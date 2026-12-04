# Core: the engine, the client layer and the web app (module petalbook.app/core).
# Run from this directory, or from the server's root with "make -C core ...".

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
ifneq ($(SHARE),)
export GOMAXPROCS := $(SHARE)
export VITEST_MAX_WORKERS := $(SHARE)
endif

.PHONY: engine web embed-web release-engine test test-fullsize test-casefold vet run clean \
	contract fmt-check tidy-check actionlint vuln secrets lint check-go check-web check \
	cross-compile web-typecheck web-lint web-format-check web-test

# The engine (cmd/petalbook-engine), which serves one local space and has no
# accounts. The web app is in it only if it was embedded before (make embed-web).
engine:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o petalbook-engine ./cmd/petalbook-engine

# The built web app, in web/dist.
web:
	npm --prefix web ci
	npm --prefix web run build

# The copy of the web app that internal/webdist embeds into the engine; git
# ignores it, and "make clean" removes it again. Old files go first so a
# renamed asset does not linger in the binary.
embed-web: web
	find internal/webdist/dist -mindepth 1 ! -name placeholder.txt -delete
	cp -R web/dist/. internal/webdist/dist/

# The engine with the web app embedded.
release-engine: embed-web
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o petalbook-engine ./cmd/petalbook-engine

# go test stops a package after 10 minutes by default; under the race detector
# on a busy CI machine that is too close, so every run gets 30.
GOTEST_TIMEOUT ?= 30m

# All the Go tests, under the race detector. A few stress and model tests use a
# smaller size there (see raceDetector in engine/index and engine/space).
# PKGS narrows the run.
PKGS ?= ./...
# The race detector also turns on checkptr, which checks every unsafe pointer
# conversion. modernc.org/sqlite is C translated to Go and does pointer
# arithmetic on almost every line, so checkptr there took about half the CPU of
# a whole test run. It is turned off for modernc.org packages only: our own code
# keeps checkptr, and memory accesses inside SQLite are still race-checked.
RACEFLAGS := -race -gcflags=modernc.org/...=-d=checkptr=0
test:
	go test $(RACEFLAGS) -timeout $(GOTEST_TIMEOUT) $(PKGS)

# The full-size stress tests: index and space use a smaller size under -race
# (raceDetector), so this runs them without it.
test-fullsize:
	go test -timeout $(GOTEST_TIMEOUT) ./engine/index ./engine/space

# The tests on a case-folding tmpfs, the way macOS and Windows treat file
# names (Linux only, needs a kernel with tmpfs casefold and user namespaces).
test-casefold:
	bash scripts/test-casefold.sh

vet:
	go vet ./...

# Serve $(SPACE) with the engine on loopback: make run SPACE=~/notes
# The Vite dev server on 5173 proxies to it, so its origins are allowed.
run: engine
	./petalbook-engine serve --space $(SPACE) --allow-origin http://localhost:5173 --allow-origin http://127.0.0.1:5173

clean:
	rm -f petalbook-engine
	find internal/webdist/dist -mindepth 1 ! -name placeholder.txt -delete

# The single-user half of the web app's API contract tests against the engine,
# which must answer as the single-user server does (and is held to the same
# recorded shapes; recording is done against the server only). It is run on
# the binary without the web app, unless "make release-engine" put it in.
contract: engine web/node_modules/.package-lock.json
	PETALBOOK_CONTRACT_SINGLE_ONLY=1 bash scripts/contract.sh ./petalbook-engine

# The web dependencies, installed only when missing so local runs stay fast.
# After package-lock.json changes, run "make web" or "npm --prefix web ci".
# npm writes this file on every install: it is older than the lock file after
# a pull that changed dependencies, and then they are installed again, as CI does.
web/node_modules/.package-lock.json: web/package-lock.json
	npm --prefix web ci

# Fails and lists the files that gofmt would change. spikes/ is left out on
# purpose: it is old exploratory code that is not built or maintained.
fmt-check:
	@out="$$(gofmt -l cmd engine client internal testguard)"; \
	if [ -n "$$out" ]; then echo "not gofmt-formatted:" >&2; echo "$$out" >&2; exit 1; fi

# go.mod and go.sum must already be what "go mod tidy" writes. This compares
# with the index, so stage a deliberate go.mod change before running it.
tidy-check:
	go mod tidy
	git diff --exit-code go.mod go.sum

# Known vulnerabilities in the standard library and in modules the code calls.
# Needs network access to the vulnerability database.
vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...

# Lints the workflow files of .github/workflows here (expressions, job wiring,
# inputs). They are named one by one, so that while Core sits in core/ of the
# server's repository actionlint does not go up to the server's workflows; with
# none here yet, it says so and passes.
actionlint:
	@command -v shellcheck >/dev/null || echo "warning: shellcheck is not installed, so actionlint does not check the run: scripts; CI does" >&2
	@set -- $(wildcard .github/workflows/*.yml .github/workflows/*.yaml); \
	if [ $$# -eq 0 ]; then echo "actionlint: no workflow files in .github/workflows"; exit 0; fi; \
	go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12 "$$@"

# Scans the git history for secrets with gitleaks (rules and the few allowed
# test values: .gitleaks.toml). The output is redacted, so a log never shows one.
# The whole history by default; CI passes the commits of the push or pull
# request: make secrets SECRETS_RANGE=main..HEAD
# Only changes to files under this directory are read ("-- ."): in a repository
# of its own that is all of it; while Core sits in core/ of the server's
# repository, it is core/ alone (the server's "make secrets" scans the rest).
GITLEAKS = github.com/zricethezav/gitleaks/v8@v8.30.1
secrets:
	@range="$(SECRETS_RANGE)"; \
	case "$$range" in 0000000000000000000000000000000000000000..*) range="-1 $${range#*..}";; esac; \
	if [ -z "$$range" ]; then range="--full-history --all --diff-filter=tuxdb"; fi; \
	go run $(GITLEAKS) git --no-banner --redact=100 --log-opts="$$range -- ." .

# Everything that only reads the code.
lint: fmt-check tidy-check vet web-typecheck web-lint web-format-check actionlint vuln secrets

# The Go checks and tests that need nothing but a Go toolchain.
check-go: fmt-check tidy-check vet test

# The web app's typecheck, lint, format check and tests.
web-typecheck: web/node_modules/.package-lock.json
	npm --prefix web run typecheck

web-lint: web/node_modules/.package-lock.json
	npm --prefix web run lint

web-format-check: web/node_modules/.package-lock.json
	npm --prefix web run format:check

web-test: web/node_modules/.package-lock.json
	npm --prefix web test

check-web: web-typecheck web-lint web-format-check web-test

# What a change to Core must pass: the Go checks and tests and the web checks,
# side by side (scripts/lanes.sh), then the contract tests against the engine.
check:
	@MAKE="$(MAKE)" bash scripts/lanes.sh go:$(HALF)='fmt-check tidy-check vet test' web:$(HALF)='web-typecheck web-lint web-format-check web-test' static='vuln' \
	  -- contract=contract

# The engine builds without cgo for every release platform; the web app is not
# embedded here. By default one target per system other than Linux, built side
# by side. Every target: make cross-compile CROSS_TARGETS="linux/amd64
# linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64"
CROSS_TARGETS ?= darwin/arm64 windows/amd64
cross-compile:
	@dir="$$(mktemp -d)"; trap 'rm -rf "$$dir"' EXIT; status=0; pids=; \
	for t in $(CROSS_TARGETS); do \
	  os=$${t%/*}; arch=$${t#*/}; \
	  ( CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -o "$$dir/petalbook-engine-$$os-$$arch" ./cmd/petalbook-engine && echo "== $$t ok" ) & \
	  pids="$$pids $$!"; \
	done; \
	for p in $$pids; do wait $$p || status=1; done; \
	exit $$status
