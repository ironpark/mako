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

.PHONY: build app dev test fmt vet hooks proto i18n-check gui-doctor clean

build:
	go build -ldflags "$(LDFLAGS)" -o bin/mako$(EXE) ./cmd/mako
	go build -ldflags "$(LDFLAGS)" -o bin/makod$(EXE) ./cmd/makod
	go build -ldflags "$(LDFLAGS)" -o bin/mako-core$(EXE) ./cmd/mako-core
	go build -ldflags "$(LDFLAGS)" -o bin/mako-gui$(EXE) ./cmd/mako-gui

# GGUI runs the ggui command at the version the release pins in
# release/toolchain.env, so `make app` and `make dev` need no ggui on PATH
# and bundle with the same CLI the release does. Override with
# `make app GGUI=ggui` to use an installed one.
GGUI_VERSION ?= $(shell sed -n 's/^GGUI_VERSION=//p' release/toolchain.env)
GGUI ?= go run github.com/ironpark/ggui/cmd/ggui@$(GGUI_VERSION)

# app bundles the desktop app for macOS with the ggui command, from ggui.toml,
# signed ad hoc: posting native notifications takes an app with a bundle
# identifier. The bundle's version is the latest tag's X.Y.Z, which
# Info.plist needs plain; the program is stamped with $(VERSION) as `build`'s are.
APP_VERSION ?= $(shell git describe --tags --abbrev=0 2>/dev/null | grep -oE '[0-9]+(\.[0-9]+){0,2}' | head -n 1)

# ggui resolves [[build.binaries]] packages from the configuration's folder,
# so the versioned copy stays beside ggui.toml, not in bin/.
app:
	@mkdir -p bin
	sed -E '$(if $(APP_VERSION),s/^version = ".*"/version = "$(APP_VERSION)"/)' ggui.toml > .ggui-app.toml
	$(GGUI) build --target macos --config .ggui-app.toml --out bin --ldflags "$(LDFLAGS)" ./cmd/mako-gui; \
		status=$$?; rm -f .ggui-app.toml; exit $$status

# dev runs the desktop app with the ggui command, rebuilding and restarting
# it whenever its code changes. Builds makod and mako-core first so auto mode finds them.
dev:
	@mkdir -p bin
	go build -ldflags "$(LDFLAGS)" -o bin/makod$(EXE) ./cmd/makod
	go build -ldflags "$(LDFLAGS)" -o bin/mako-core$(EXE) ./cmd/mako-core
	PATH="$(CURDIR)/bin:$$PATH" $(GGUI) dev ./cmd/mako-gui

test:
	go test ./...
	go test -count=1 ./internal/sys/makoenv

fmt:
	gofmt -l -w .

hooks:
	git config core.hooksPath .githooks

vet:
	go vet ./...
	go vet -tags e2e ./internal/e2e
	go test -tags e2e -c -o $(if $(filter Windows_NT,$(OS)),NUL,/dev/null) ./internal/e2e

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
