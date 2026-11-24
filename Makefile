DB_CONTAINER ?= go-tenancy-testdb
DB_PORT ?= 55432
DB_URL ?= postgres://postgres:postgres@localhost:$(DB_PORT)/tenancy?sslmode=disable

.PHONY: test test-fast testdb lint fmt tidy

test: ## Run the full suite (throwaway Postgres via testcontainers-go; needs Docker)
	go test -race ./...

testdb: ## Start (or reuse) a persistent local Postgres for fast test runs
	docker start $(DB_CONTAINER) 2>/dev/null || \
	docker run -d --name $(DB_CONTAINER) -p $(DB_PORT):5432 \
		-e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=tenancy postgres:17-alpine

test-fast: testdb ## Run the suite against the persistent container (no cold boot)
	TEST_DATABASE_URL=$(DB_URL) go test -race ./...

lint: ## go vet plus a gofmt drift check
	go vet ./...
	@test -z "$$(gofmt -l .)" || (gofmt -l . && echo 'files need gofmt: run make fmt' && exit 1)

fmt: ## Format all Go sources
	gofmt -w .

tidy: ## Tidy go.mod and go.sum
	go mod tidy
