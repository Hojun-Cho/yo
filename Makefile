-include config.mk

GO       ?= go
PREFIX   ?= $(HOME)/.local/bin
APP_DIR  ?= $(HOME)/Applications
SIGN_ID  ?=
UNAME_S  := $(shell uname -s)
ifneq ($(UNAME_S),Darwin)
GO_ENV   := CGO_ENABLED=0
endif

.PHONY: all build build-go test install install-go clean

all: build

build-go:
	@mkdir -p build
	$(GO_ENV) $(GO) build -o build/yo ./cmd/yo
	$(GO_ENV) $(GO) build -o build/plumb ./cmd/plumb
	$(GO_ENV) $(GO) build -o build/to ./cmd/to

build: build-go
ifeq ($(UNAME_S),Darwin)
	$(MAKE) -C show build
endif

test:
	$(GO) test -race -shuffle=on -timeout 30s -count=1 ./...
	$(GO) vet ./...
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) vet ./...
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GO) vet ./...
	sh -n examples/B examples/linux/plumb examples/linux/show
	bash -n examples/osc7.sh
ifeq ($(UNAME_S),Darwin)
	$(MAKE) -C show test
endif

install-go: build-go
	@set -eu; \
	mkdir -p "$(PREFIX)"; \
	trap 'rm -f "$(PREFIX)/.yo.new" "$(PREFIX)/.plumb.new" "$(PREFIX)/.to.new"' EXIT; \
	put() { \
		install -m 755 "build/$$1" "$(PREFIX)/.$$1.new"; \
		mv -f "$(PREFIX)/.$$1.new" "$(PREFIX)/$$1"; \
	}; \
	if [ "$(UNAME_S)" = "Darwin" ] && [ -n "$(SIGN_ID)" ]; then \
		install -m 755 build/yo "$(PREFIX)/.yo.new"; \
		codesign --force --sign "$(SIGN_ID)" -i local.yo "$(PREFIX)/.yo.new"; \
		codesign --verify --strict "$(PREFIX)/.yo.new"; \
		mv -f "$(PREFIX)/.yo.new" "$(PREFIX)/yo"; \
	else \
		put yo; \
	fi; \
	put plumb; \
	put to

install: build
	@set -eu; \
	prefix="$(PREFIX)"; \
	[ -n "$$prefix" ] || { echo "PREFIX cannot be empty" >&2; exit 1; }; \
	case "$$prefix" in /*) ;; *) prefix="$$(pwd)/$$prefix" ;; esac; \
	app_dir="$(APP_DIR)"; \
	[ -n "$$app_dir" ] || { echo "APP_DIR cannot be empty" >&2; exit 1; }; \
	case "$$app_dir" in /*) ;; *) app_dir="$$(pwd)/$$app_dir" ;; esac; \
	if [ "$(UNAME_S)" = "Darwin" ]; then \
		[ -n "$(SIGN_ID)" ] || { echo "pass SIGN_ID=<SHA1> or save SIGN_ID=<SHA1> in config.mk; run: security find-identity -v -p codesigning" >&2; exit 1; }; \
		$(MAKE) --no-print-directory install-go SIGN_ID="$(SIGN_ID)" PREFIX="$$prefix"; \
		$(MAKE) --no-print-directory -C show install SIGN_ID="$(SIGN_ID)" PREFIX="$$prefix" APP_DIR="$$app_dir"; \
	else \
		$(MAKE) --no-print-directory install-go PREFIX="$$prefix"; \
	fi

clean:
	rm -rf build show/build
