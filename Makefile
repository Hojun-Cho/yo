-include config.mk

PREFIX  ?= $(HOME)/.local/bin
APP_DIR ?= $(HOME)/Applications
CGO     := $(if $(filter Darwin,$(shell uname)),1,0)

.PHONY: build test install clean

build:
	CGO_ENABLED=$(CGO) go build -o build/ ./cmd/yo ./cmd/plumb ./cmd/to
	@[ "$(CGO)" = 0 ] || $(MAKE) -C show

test:
	go test -race -shuffle=on ./...
	go vet ./...
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go vet ./...
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go vet ./...
	sh -n examples/B examples/linux/*
	bash -n examples/osc7.sh
	@[ "$(CGO)" = 0 ] || $(MAKE) -C show test

install:
	CGO_ENABLED=$(CGO) GOBIN=$(PREFIX) go install ./cmd/yo ./cmd/plumb ./cmd/to
	@[ -z "$(SIGN_ID)" ] || codesign -fs "$(SIGN_ID)" -i local.yo $(PREFIX)/yo
	@[ "$(CGO)" = 0 ] || $(MAKE) -C show install PREFIX=$(PREFIX) APP_DIR=$(APP_DIR) SIGN_ID=$(SIGN_ID)

clean:
	rm -rf build show/build
