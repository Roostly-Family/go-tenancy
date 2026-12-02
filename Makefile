BENCHTIME ?= 1s
FUZZTIME ?= 30s
FUZZMINIMIZETIME ?= 5s

.PHONY: test test-unit bench bench-stat fuzz lint apidiff vulncheck fmt tidy

GOVULNCHECK_VERSION ?= v1.10.0

test: ## Run the full suite (each test binary starts a throwaway PostgreSQL; needs Docker)
	go test -race -count=1 ./...

test-unit: ## Run the unit tests only: no database, no Docker
	go test -race -count=1 -short ./...

bench: ## Run the performance suite once
	go test -run '^$$' -bench . -benchmem -benchtime=$(BENCHTIME) ./...

bench-stat: ## Run the performance suite 10x for benchstat comparison
	go test -run '^$$' -bench . -benchmem -count=10 ./...

# Each execution costs four transactions, so Go's default 60s
# minimization budget per new-coverage input would consume the whole
# session; a short cap keeps the time in the search itself.
fuzz: ## Fuzz tenant IDs for FUZZTIME (default 30s); seeds run in make test
	go test -run '^$$' -fuzz=FuzzTenantIDIsInert -fuzztime=$(FUZZTIME) -fuzzminimizetime=$(FUZZMINIMIZETIME) .

lint: ## go vet plus a gofmt drift check
	go vet ./...
	@test -z "$$(gofmt -l .)" || (gofmt -l . && echo 'files need gofmt: run make fmt' && exit 1)

apidiff: ## Fail on an incompatible API change against the latest tag
	@scripts/apidiff.sh

vulncheck: ## Fail on a known vulnerability the code calls (queries vuln.go.dev)
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

fmt: ## Format all Go sources
	gofmt -w .

tidy: ## Tidy go.mod and go.sum
	go mod tidy
