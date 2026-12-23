BENCHTIME ?= 1s
FUZZTIME ?= 30s
FUZZMINIMIZETIME ?= 5s
MODULES ?= . tenancytest integration examples

.PHONY: test test-unit bench bench-stat fuzz lint apidiff vulncheck fmt tidy tidy-diff

GOVULNCHECK_VERSION ?= v1.10.0

test: ## Run the full suite across all modules (starts throwaway PostgreSQL; needs Docker)
	@for mod in $(MODULES); do \
		echo "==> test $$mod"; \
		(cd "$$mod" && go test -race -count=1 ./...) || exit $$?; \
	done

test-unit: ## Run the unit tests only: no database, no Docker
	@for mod in $(MODULES); do \
		echo "==> test-unit $$mod"; \
		(cd "$$mod" && go test -race -count=1 -short ./...) || exit $$?; \
	done

bench: ## Run the performance suite once
	go test -run '^$$' -bench . -benchmem -benchtime=$(BENCHTIME) ./...
	(cd integration && go test -run '^$$' -bench . -benchmem -benchtime=$(BENCHTIME) ./...)

bench-stat: ## Run the performance suite 10x for benchstat comparison
	go test -run '^$$' -bench . -benchmem -count=10 ./...
	(cd integration && go test -run '^$$' -bench . -benchmem -count=10 ./...)

# Each execution costs four transactions, so Go's default 60s
# minimization budget per new-coverage input would consume the whole
# session; a short cap keeps the time in the search itself.
fuzz: ## Fuzz tenant IDs for FUZZTIME (default 30s); seeds run in make test
	(cd integration && go test -run '^$$' -fuzz=FuzzTenantIDIsInert -fuzztime=$(FUZZTIME) -fuzzminimizetime=$(FUZZMINIMIZETIME) .)

lint: ## go vet plus a gofmt drift check across all modules
	@for mod in $(MODULES); do \
		echo "==> vet $$mod"; \
		(cd "$$mod" && go vet ./...) || exit $$?; \
	done
	@test -z "$$(gofmt -l .)" || (gofmt -l . && echo 'files need gofmt: run make fmt' && exit 1)

apidiff: ## Fail on an incompatible API change against the latest tag
	@scripts/apidiff.sh

vulncheck: ## Fail on a known vulnerability the code calls (queries vuln.go.dev)
	@for mod in $(MODULES); do \
		echo "==> vulncheck $$mod"; \
		(cd "$$mod" && go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...) || exit $$?; \
	done

fmt: ## Format all Go sources
	gofmt -w .

tidy: ## Tidy go.mod and go.sum across all modules
	@for mod in $(MODULES); do \
		echo "==> tidy $$mod"; \
		(cd "$$mod" && go mod tidy) || exit $$?; \
	done

tidy-diff: ## Verify go.mod and go.sum are tidy across all modules
	@for mod in $(MODULES); do \
		echo "==> tidy-diff $$mod"; \
		(cd "$$mod" && go mod tidy -diff) || exit $$?; \
	done
