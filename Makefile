PREFIX ?= $(HOME)/.local
GO ?= go

.PHONY: build install test vet lint check

build:
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/uplink .

install: build
	install -d "$(DESTDIR)$(PREFIX)/bin"
	install -m 0755 bin/uplink "$(DESTDIR)$(PREFIX)/bin/uplink"

test:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

lint:
	golangci-lint fmt
	golangci-lint run

check: lint test vet build
