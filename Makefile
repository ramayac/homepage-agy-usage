.PHONY: help build test lint vuln fuzz clean

BINARY      := homepage-agy-usage
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT      ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE        ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

CGO_ENABLED ?= 0
export CGO_ENABLED

LDFLAGS     := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)
GOFLAGS     := -trimpath -buildvcs=false

help: ## Show available Makefile targets
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-10s\033[0m %s\n", $$1, $$2}'

build: ## Build stripped static binary
	go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(BINARY) .

test: ## Run all unit and real-binary E2E tests
	go test -v ./...

lint: ## Run go vet and gofmt checks
	go vet ./...
	@test -z "$$(gofmt -l .)" || (echo "Run gofmt -s -w . on:" && gofmt -l . && exit 1)

vuln: ## Run govulncheck vulnerability scan
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

fuzz: ## Run FuzzParseUsageJSON and FuzzParseConfig for 5s each
	go test -fuzz=^FuzzParseUsageJSON$$ -fuzztime=5s .
	go test -fuzz=^FuzzParseConfig$$ -fuzztime=5s .

clean: ## Remove built binary
	rm -f $(BINARY)
