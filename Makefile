BENCHTIME ?= 1s
FUZZTIME ?= 30s
FUZZMINIMIZETIME ?= 5s
MODULES ?= . tenancytest integration examples examples/routers examples/river
STATICCHECK_VERSION ?= v0.8.2
GOVULNCHECK_VERSION ?= v1.10.0
COVER_MIN ?= 80
TX_EMPTY_MAX_ALLOCS ?= 65

.PHONY: test test-unit test-cover bench bench-stat check-allocs fuzz lint apidiff vulncheck fmt tidy tidy-diff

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

test-cover: ## Enforce root module unit-test coverage floor (default $(COVER_MIN)%)
	@cov=$$(go test -short -coverprofile=/tmp/go-tenancy-cover.out ./... | awk '/coverage:/ {print $$0}' | tail -n 1 | sed -n 's/.*coverage: \([0-9.]*\)%.*/\1/p'); \
	rm -f /tmp/go-tenancy-cover.out; \
	echo "root coverage: $${cov}% (floor $(COVER_MIN)%)"; \
	awk -v c="$$cov" -v f="$(COVER_MIN)" 'BEGIN { if (c + 0 < f + 0) exit 1 }'

bench: ## Run the performance suite once
	go test -run '^$$' -bench . -benchmem -benchtime=$(BENCHTIME) ./...
	(cd integration && go test -run '^$$' -bench . -benchmem -benchtime=$(BENCHTIME) ./...)

bench-stat: ## Run the performance suite 10x for benchstat comparison
	go test -run '^$$' -bench . -benchmem -count=10 ./...
	(cd integration && go test -run '^$$' -bench . -benchmem -count=10 ./...)

check-allocs: ## Fail if BenchmarkTxEmpty exceeds $(TX_EMPTY_MAX_ALLOCS) allocs/op
	@out=$$(cd integration && go test -run '^$$' -bench '^BenchmarkTxEmpty$$' -benchmem -benchtime=100x .); \
	echo "$$out"; \
	allocs=$$(echo "$$out" | awk '/^BenchmarkTxEmpty-/ {print $$7}'); \
	echo "BenchmarkTxEmpty allocs/op: $$allocs (max $(TX_EMPTY_MAX_ALLOCS))"; \
	test -n "$$allocs" && awk -v a="$$allocs" -v m="$(TX_EMPTY_MAX_ALLOCS)" 'BEGIN { if (a + 0 > m + 0) exit 1 }'

# Each execution costs four transactions, so Go's default 60s
# minimization budget per new-coverage input would consume the whole
# session; a short cap keeps the time in the search itself.
fuzz: ## Fuzz tenant IDs for FUZZTIME (default 30s); seeds run in make test
	(cd integration && go test -run '^$$' -fuzz=FuzzTenantIDIsInert -fuzztime=$(FUZZTIME) -fuzzminimizetime=$(FUZZMINIMIZETIME) .)

lint: ## go vet, staticcheck, plus a gofmt drift check across all modules
	@for mod in $(MODULES); do \
		echo "==> vet $$mod"; \
		(cd "$$mod" && go vet ./...) || exit $$?; \
		echo "==> staticcheck $$mod"; \
		(cd "$$mod" && go run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) ./...) || exit $$?; \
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
