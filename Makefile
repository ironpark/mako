export GOEXPERIMENT := $(shell sed -n 's/^GOEXPERIMENT=//p' release/toolchain.env)

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X github.com/ironpark/mako/internal/wire/config.Version=$(VERSION)

# Nothing mako builds needs cgo (DEVELOP.md); building without it keeps the
# standard library's and the dependencies' optional cgo out too, so the
# binaries are the same wherever they are built. Override with
# `make CGO_ENABLED=1`.
CGO_ENABLED ?= 0
export CGO_ENABLED

# EXE is the binaries' suffix: .exe on Windows.
EXE := $(if $(filter Windows_NT,$(OS)),.exe,)

.PHONY: build app dev test test-fast test-impact test-homun-inject homun-gen-check mutation-gate fmt vet gui-vet hooks proto i18n-check gui-doctor clean

build:
	go build -ldflags "$(LDFLAGS)" -o bin/mako$(EXE) ./cmd/mako
	go build -ldflags "$(LDFLAGS)" -o bin/makod$(EXE) ./cmd/makod
	go build -ldflags "$(LDFLAGS)" -o bin/mako-core$(EXE) ./cmd/mako-core
	go build -ldflags "$(LDFLAGS)" -o bin/mako-gui$(EXE) ./cmd/mako-gui

# GGUI runs the ggui command at the version the release pins in
# release/toolchain.env, so `make app` and `make dev` need no ggui on PATH
# and bundle with the same CLI the release does. Override with
# `make app GGUI=ggui` to use an installed one.
GGUI_CLI_VERSION ?= $(shell sed -n 's/^GGUI_CLI_VERSION=//p' release/toolchain.env)
GGUI ?= go run github.com/ironpark/ggui/cmd/ggui@$(GGUI_CLI_VERSION)

# app bundles the desktop app for macOS with the ggui command, from ggui.toml,
# signed ad hoc: posting native notifications takes an app with a bundle
# identifier. The bundle's version is the latest tag's X.Y.Z, which
# Info.plist needs plain; the program is stamped with $(VERSION) as `build`'s are.
APP_VERSION ?= $(shell git describe --tags --abbrev=0 2>/dev/null | grep -oE '[0-9]+(\.[0-9]+){0,2}' | head -n 1)

app:
	go run ./release/macos-libs.go "$$(go env GOARCH)" bin/macos-libs
	$(GGUI) build --target macos --tags gostty_noembed,wasmtime_noembed \
		--dylib bin/macos-libs/libgostty_zigo.dylib --dylib bin/macos-libs/libwasmtime.dylib \
		$(if $(APP_VERSION),--version "$(APP_VERSION)") --out bin --ldflags "$(LDFLAGS)" ./cmd/mako-gui

# dev runs the desktop app with the ggui command, rebuilding and restarting
# it whenever its code changes.
dev:
	$(GGUI) dev ./cmd/mako-gui

test:
	go test ./...
	go test -count=1 ./internal/sys/makoenv

# test-fast runs every test, each package's in several processes at once, dealt
# out by how long each took the last time. ARGS takes its flags and packages:
# make test-fast ARGS="-race ./internal/app/daemon".
# Override TESTFAST=testfast when testfast is already on PATH.
TESTFAST ?= go run github.com/ggstaxx/tools/cmd/testfast@v0.7.0
TESTIMPACT ?= go run github.com/ggstaxx/tools/cmd/testimpact@v0.7.0

test-fast:
	$(TESTFAST) $(ARGS)

# test-impact runs only tests affected by local changes using ggstaxx/tools v0.7.0.
# ARGS takes testimpact run flags (e.g. make test-impact ARGS="-depth 1 -json").
test-impact:
	$(TESTIMPACT) run $(ARGS)

# test-homun-inject runs homun overlay-injected crash-consistency DST suites.
# Override HOMUN_CLI=homun when homun v0.18.0+ is already on PATH.
HOMUN_CLI ?= go run github.com/ironpark/homun/cmd/homun@v0.18.0

homun-gen-check:
	$(HOMUN_CLI) gen -check -dir=./internal/wire/uiblock

test-homun-inject: homun-gen-check
	$(HOMUN_CLI) test -inject=os -tags=homun_inject -count=1 -run '^TestWriteModeCrashConsistencyHomun$$' ./pkg/fsutil
	$(HOMUN_CLI) test -inject=os -inject-pkg=./pkg/fsutil,./internal/app/daemon/sessionstore -tags=homun_inject -count=1 -run '^TestSessionStore(V1Migration|Commit)CrashConsistencyHomun$$' ./internal/app/daemon/sessionstore
	$(HOMUN_CLI) test -inject=os -inject-pkg=./pkg/fsutil,./internal/sys/providervault -tags=homun_inject -count=1 -run '^TestVaultCrashConsistencyHomun$$' ./internal/sys/providervault
	$(HOMUN_CLI) test -inject=os -inject-pkg=./pkg/fsutil,./internal/plugin/store -tags=homun_inject -count=1 -run '^TestStoreCrashConsistencyAndPinningHomun$$' ./internal/plugin/store
	$(HOMUN_CLI) test -inject=os,time -inject-pkg=./pkg/fsutil,./internal/agent/routines -tags=homun_inject -count=1 -run '^TestRoutinesClockAndStateCrashConsistencyHomun$$' ./internal/agent/routines
	$(HOMUN_CLI) test -inject=time -tags=homun_inject -count=1 -run '^TestAgentStoreClockJumpHomun$$' ./internal/wire/uiblock/agentstore
	$(HOMUN_CLI) test -inject=sched -tags=homun_inject -count=1 -run '^TestSessionStoreLeaseHomeGateShutdownSchedHomun$$' ./internal/app/daemon/sessionstore
	$(HOMUN_CLI) test -inject=sched -tags=homun_inject -count=1 -run '^TestOpenForwardLifecycleSchedHomun$$' ./internal/mesh/openforward
	$(HOMUN_CLI) test -inject=sched -tags=homun_inject -count=1 -run '^TestWebProxyDisconnectAndCloseRaceSchedHomun$$' ./internal/mesh/webproxy
	$(HOMUN_CLI) test -inject=sched -tags=homun_inject -count=1 -run '^TestAgentStoreConcurrentSchedHomun$$' ./internal/wire/uiblock/agentstore

mutation-gate:
	go test -v -count=1 -tags=mutation_gate -run '^TestPR173SemanticMutationGate$$' ./internal/app/daemon

fmt:
	gofmt -l -w .

hooks:
	git config core.hooksPath .githooks

# The CLI has its own module version. Without the project's ggui sources
# in the module cache, its vet pass guesses which builders return values.
gui-vet:
	go mod download github.com/ironpark/ggui
	$(GGUI) vet --tests ./...

vet: gui-vet
	go vet ./...
	go vet -tags mutation_gate ./internal/app/daemon
	go vet -tags e2e ./e2e/gui
	go test -tags e2e -c -o $(if $(filter Windows_NT,$(OS)),NUL,/dev/null) ./e2e/gui

# proto lints the protocol's schema and generates its messages into
# internal/protocol, and the Android app's; the generated code is
# committed, so only a schema change needs buf.
proto:
	buf lint
	buf generate
	buf generate --template app/android/buf.gen.yaml

# i18n-check checks translation catalogs against the GUI sources using the
# [i18n] configuration in ggui.toml.
i18n-check:
	$(GGUI) i18n check

# gui-doctor runs ggui's environment, manifest, and translation checks.
gui-doctor:
	$(GGUI) doctor

clean:
	rm -rf bin
