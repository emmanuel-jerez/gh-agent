PREFIX  ?= $(HOME)/.local
VERSION ?= 0.1.0
GO      ?= $(shell command -v go 2>/dev/null || echo $(HOME)/.local/go/bin/go)

.PHONY: build install test vet check records clean

build:
	$(GO) build -trimpath -ldflags "-s -w -X gh-agent/internal/cli.Version=$(VERSION)" -o bin/gh-agent ./cmd/gh-agent

install: build
	install -d $(PREFIX)/bin
	install -m 755 bin/gh-agent $(PREFIX)/bin/gh-agent

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

# The project check: vet, tests, and the decision/bug records.
check: vet test records

records:
	@if command -v agent-records >/dev/null 2>&1; then agent-records check; \
	else echo "agent-records is not installed; records check skipped"; fi

clean:
	rm -rf bin
