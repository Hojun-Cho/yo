-include ../config.mk

ARCH       := $(shell uname -m)
SWIFTFLAGS ?= -O -warnings-as-errors -target $(ARCH)-apple-macos14.0
PREFIX     ?= $(HOME)/.local/bin
APP_DIR    ?= $(HOME)/Applications
COMMON     := src/common/spawn.swift src/common/chrome.swift

.PHONY: all test install clean

all: build/show build/glass

build/show: $(COMMON) src/show/core.swift src/show/main.swift
	@mkdir -p build
	swiftc $(SWIFTFLAGS) $^ -framework AppKit -o $@

build/glass: $(COMMON) src/glass/config.swift src/glass/core.swift src/glass/main.swift
	@mkdir -p build
	swiftc $(SWIFTFLAGS) $^ -framework AppKit -framework ApplicationServices -framework Carbon -o $@

test: all
	@mkdir -p build
	swiftc $(SWIFTFLAGS) src/common/spawn.swift tests/harness.swift tests/common_test.swift -o build/common_test && ./build/common_test
	swiftc $(SWIFTFLAGS) src/common/spawn.swift src/show/core.swift tests/harness.swift tests/show_core_test.swift -o build/show_core_test && ./build/show_core_test
	swiftc $(SWIFTFLAGS) src/common/spawn.swift tests/harness.swift tests/show_cli_test.swift -o build/show_cli_test && ./build/show_cli_test
	swiftc $(SWIFTFLAGS) src/common/spawn.swift src/glass/config.swift src/glass/core.swift tests/harness.swift tests/glass_test.swift -framework Carbon -o build/glass_test && ./build/glass_test

install: all
	install -d $(PREFIX)
	install -m 755 build/show $(PREFIX)/show
	@test -n "$(SIGN_ID)" || { echo "SIGN_ID required" >&2; exit 1; }
	rm -rf build/glass.app $(APP_DIR)/glass.app
	install -d build/glass.app/Contents/MacOS $(APP_DIR)
	install -m 755 build/glass build/glass.app/Contents/MacOS/glass
	install -m 644 src/glass/Info.plist build/glass.app/Contents/Info.plist
	codesign -fs "$(SIGN_ID)" build/glass.app
	pkill -x glass 2>/dev/null || true
	mv build/glass.app $(APP_DIR)/glass.app
	open -ng $(APP_DIR)/glass.app

clean:
	rm -rf build
