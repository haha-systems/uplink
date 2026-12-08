PREFIX ?= $(HOME)/.local
GO ?= go
GOLANGCI_LINT ?= golangci-lint
GOVULNCHECK ?= ./bin/tools/govulncheck
FUZZ_TIME ?= 10s

GO_LINT_VERSION := v2.15.0
GO_VULN_VERSION := v1.10.0
SBOM_VERSION := v1.12.0
FUZZ_TARGETS := FuzzPathValidation FuzzGlobHandling FuzzPagination FuzzGitIndex FuzzGitPackEntry

.PHONY: build install test vet lint check-format check vuln fuzz ci-tools release

build:
	CGO_ENABLED=0 $(GO) build -mod=readonly -trimpath -o bin/uplink .

install: build
	install -d "$(DESTDIR)$(PREFIX)/bin"
	install -m 0755 bin/uplink "$(DESTDIR)$(PREFIX)/bin/uplink"

test:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

lint:
	$(GOLANGCI_LINT) fmt
	$(GOLANGCI_LINT) run

check-format:
	@diff=$$($(GOLANGCI_LINT) fmt --diff) || { printf '%s\n' "$$diff"; exit 1; }; \
		test -z "$$diff" || { printf '%s\n' "$$diff"; exit 1; }

check: check-format test vet build
	$(GOLANGCI_LINT) run --fix=false --output.text.path=stdout --output.text.print-linter-name=true

ci-tools:
	GOTOOLCHAIN="$$($(GO) env GOVERSION)" GOBIN="$(CURDIR)/bin/tools" $(GO) install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GO_LINT_VERSION)
	GOTOOLCHAIN="$$($(GO) env GOVERSION)" GOBIN="$(CURDIR)/bin/tools" $(GO) install golang.org/x/vuln/cmd/govulncheck@$(GO_VULN_VERSION)

vuln: build
	CGO_ENABLED=0 $(GOVULNCHECK) -scan package ./...
	$(GOVULNCHECK) -mode=binary bin/uplink

fuzz:
	@set -e; for target in $(FUZZ_TARGETS); do \
		$(GO) test -run '^$$' -fuzz "^$${target}$$" -fuzztime "$(FUZZ_TIME)" -parallel 2 .; \
	done

release:
	GOTOOLCHAIN="$$($(GO) env GOVERSION)" GOBIN="$(CURDIR)/bin/tools" $(GO) install github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@$(SBOM_VERSION)
	GO="$(GO)" bash scripts/package-release.sh
