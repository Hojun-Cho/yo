-include ../config.mk
-include config.mk

SWIFTC      ?= swiftc
ARCH        := $(shell uname -m)
SWIFTFLAGS  ?= -O -warnings-as-errors -target $(ARCH)-apple-macos14.0
PREFIX      ?= $(HOME)/.local/bin
APP_DIR     ?= $(HOME)/Applications
SIGN_ID     ?=

.PHONY: all build test install install-show install-glass clean

all: build

build: build/show build/glass

build/show: src/common/spawn.swift src/common/chrome.swift src/show/core.swift src/show/main.swift
	@mkdir -p build
	$(SWIFTC) $(SWIFTFLAGS) $^ -framework AppKit -o $@

build/glass: src/common/spawn.swift src/common/chrome.swift src/glass/config.swift src/glass/core.swift src/glass/main.swift
	@mkdir -p build
	$(SWIFTC) $(SWIFTFLAGS) $^ -framework AppKit -framework ApplicationServices -framework Carbon -o $@

build/common_test: src/common/spawn.swift tests/harness.swift tests/common_test.swift
	@mkdir -p build
	$(SWIFTC) $(SWIFTFLAGS) $^ -o $@

build/show_core_test: src/common/spawn.swift src/show/core.swift tests/harness.swift tests/show_core_test.swift
	@mkdir -p build
	$(SWIFTC) $(SWIFTFLAGS) $^ -o $@

build/show_cli_test: src/common/spawn.swift tests/harness.swift tests/show_cli_test.swift
	@mkdir -p build
	$(SWIFTC) $(SWIFTFLAGS) $^ -o $@

build/glass_test: src/common/spawn.swift src/glass/config.swift src/glass/core.swift tests/harness.swift tests/glass_test.swift
	@mkdir -p build
	$(SWIFTC) $(SWIFTFLAGS) $^ -framework Carbon -o $@

test: build build/common_test build/show_core_test build/show_cli_test build/glass_test
	./build/common_test
	./build/show_core_test
	./build/show_cli_test
	./build/glass_test
	@echo "all tests: PASS"

install: install-show install-glass

install-show: build/show
	@set -eu; \
	prefix="$(PREFIX)"; \
	[ -n "$$prefix" ] || { echo "PREFIX cannot be empty" >&2; exit 1; }; \
	case "$$prefix" in /*) ;; *) prefix="$$(pwd)/$$prefix" ;; esac; \
	mkdir -p "$$prefix"; \
	install -m 755 build/show "$$prefix/show"

install-glass: build/glass src/glass/Info.plist
	@set -eu; \
	id="$(SIGN_ID)"; \
	if [ -z "$$id" ]; then \
		echo "error: SIGN_ID is required (pass SIGN_ID=<SHA1> or set it in config.mk; run: security find-identity -v -p codesigning)" >&2; \
		exit 1; \
	fi; \
	dir="$(APP_DIR)"; \
	[ -n "$$dir" ] || { echo "APP_DIR cannot be empty" >&2; exit 1; }; \
	case "$$dir" in /*) ;; *) dir="$$(pwd)/$$dir" ;; esac; \
	app="$$dir/glass.app"; \
	/usr/bin/plutil -lint src/glass/Info.plist >/dev/null; \
	staged=""; \
	trap 'rm -rf $${staged:+"$$staged"}' EXIT; \
	mkdir -p "$$dir"; \
	staged=$$(mktemp -d "$$dir/.glass.app.stage.XXXXXX"); \
	mkdir -p "$$staged/glass.app/Contents/MacOS"; \
	chmod 755 "$$staged/glass.app"; \
	install -m 755 build/glass "$$staged/glass.app/Contents/MacOS/glass"; \
	install -m 644 src/glass/Info.plist "$$staged/glass.app/Contents/Info.plist"; \
	codesign --force --sign "$$id" "$$staged/glass.app"; \
	codesign --verify --strict "$$staged/glass.app"; \
	pkill -u "$$(id -u)" -x glass 2>/dev/null || true; \
	if [ -e "$$app" ]; then mv "$$app" "$$staged/glass.app.old"; fi; \
	if ! mv "$$staged/glass.app" "$$app"; then \
		if [ -e "$$staged/glass.app.old" ]; then mv "$$staged/glass.app.old" "$$app" || true; fi; \
		exit 1; \
	fi; \
	open -n -g "$$app"

clean:
	rm -rf build
