DB_PORT ?= 55432
DB_URL ?= postgres://postgres:postgres@localhost:$(DB_PORT)/tenancy?sslmode=disable
BENCHTIME ?= 1s
FUZZTIME ?= 30s
FUZZMINIMIZETIME ?= 5s

.PHONY: test testdb testdb-reset bench bench-stat fuzz lint fmt tidy

test: testdb ## Run the full suite (boots the test database via docker compose)
	TEST_DATABASE_URL=$(DB_URL) go test -race -count=1 ./...

testdb: ## Boot (or reuse) the persistent test database via docker compose
	DB_PORT=$(DB_PORT) docker compose up -d --wait testdb

testdb-reset: ## Stop the test database and delete its data
	docker compose down -v

bench: testdb ## Run the performance suite once
	TEST_DATABASE_URL=$(DB_URL) go test -run '^$$' -bench . -benchmem -benchtime=$(BENCHTIME) ./...

bench-stat: testdb ## Run the performance suite 10x for benchstat comparison
	TEST_DATABASE_URL=$(DB_URL) go test -run '^$$' -bench . -benchmem -count=10 ./...

# Each execution costs four transactions, so Go's default 60s
# minimization budget per new-coverage input would consume the whole
# session; a short cap keeps the time in the search itself.
fuzz: testdb ## Fuzz tenant IDs for FUZZTIME (default 30s); seeds run in make test
	TEST_DATABASE_URL=$(DB_URL) go test -run '^$$' -fuzz=FuzzTenantIDIsInert -fuzztime=$(FUZZTIME) -fuzzminimizetime=$(FUZZMINIMIZETIME) .

lint: ## go vet plus a gofmt drift check
	go vet ./...
	@test -z "$$(gofmt -l .)" || (gofmt -l . && echo 'files need gofmt: run make fmt' && exit 1)

fmt: ## Format all Go sources
	gofmt -w .

tidy: ## Tidy go.mod and go.sum
	go mod tidy
