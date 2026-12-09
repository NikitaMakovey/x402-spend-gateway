.PHONY: up down test db-test migrate lint build run contracts e2e

up:
	docker compose up -d --wait
down:
	docker compose down -v
build:
	go build -o bin/spendgate ./cmd/gateway
	go build -o bin/spendctl ./cmd/spendctl
	go build -o bin/spendgate-mcp ./cmd/spendgate-mcp
# The binary reads only the environment: load .env (if present) first.
run:
	set -a; if [ -f .env ]; then . ./.env; fi; set +a; go run ./cmd/gateway
# Postgres-backed tests start a throwaway container (testcontainers-go) per
# package and skip without docker. SPENDGATE_TEST_DATABASE_URL=postgres://...
# uses an existing server instead (a temporary database per package).
test:
	go test -race -count=1 ./...
# Only the Postgres-backed packages; fails instead of skipping without a database.
# RAPID_CHECKS=500 make db-test runs the ledger property test longer.
DB_PKGS := ./internal/store/... ./internal/agents/... ./internal/intents/... ./internal/ledger/... ./internal/idempotency/... \
	./internal/signer/... ./internal/finality/... ./internal/recovery/... ./internal/budgets/... ./internal/payments/... \
	./internal/mandates/... ./internal/admin/... ./internal/indexer/... ./internal/recon/... ./cmd/gateway/... ./test/e2e/...
db-test:
	SPENDGATE_REQUIRE_DB=1 go test -race -count=1 $(DB_PKGS)
# Applies the embedded migrations to DATABASE_URL (e.g. after `make up`).
GOOSE_VERSION := v3.30.2
DATABASE_URL ?= postgres://spendgate:spendgate@localhost:5432/spendgate?sslmode=disable
migrate:
	go run github.com/pressly/goose/v3/cmd/goose@$(GOOSE_VERSION) -dir internal/store/migrations postgres "$(DATABASE_URL)" up
# SDK-only payment e2e plus the gateway e2e (Postgres via docker; the gateway
# tests skip without it unless SPENDGATE_REQUIRE_DB is set).
e2e:
	go test -race -count=1 -v ./test/e2e/
# golangci-lint must be built with go >= go.mod's version; pinned to match CI.
GOLANGCI_LINT_VERSION := v2.15.0
lint:
	go vet ./...
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run

# Regenerates the test token ABI/BIN and Go bindings (needs docker).
# Pinned by digest (linux/amd64 manifest) so a re-pushed tag cannot change the build.
SOLC_IMAGE := ethereum/solc:0.8.28@sha256:b3b83d65e1eae916b58e0c19b9051afa7ffc93e00f8210196639dee794a2a98a
GETH_VERSION := v1.17.2
contracts:
	docker run --rm --platform linux/amd64 -v $(CURDIR)/test/contracts:/src $(SOLC_IMAGE) \
		--optimize --abi --bin --overwrite -o /src /src/MockUSDC3009.sol
	go run github.com/ethereum/go-ethereum/cmd/abigen@$(GETH_VERSION) \
		--abi test/contracts/MockUSDC3009.abi --bin test/contracts/MockUSDC3009.bin \
		--pkg mockusdc --type MockUSDC3009 --out internal/testchain/mockusdc/mockusdc.go
