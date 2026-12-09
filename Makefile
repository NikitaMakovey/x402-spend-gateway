.PHONY: up down test db-test migrate lint build run contracts contracts-batch e2e e2e-batch e2e-batch-up e2e-batch-down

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
# Cross-repo batch-settlement e2e (R2): anvil + the official contracts +
# MockUSDC3009, Postgres and the Rust hub built from HUB_REPO_DIR (an
# x402-batch-settlement-rs checkout) in docker; the gateway runs in the test.
# 1000 paid requests -> exactly one claim; books == hub == chain; recon clean.
#   HUB_REPO_DIR=/path/to/x402-batch-settlement-rs make e2e-batch
# E2E_BATCH_KEEP=1 leaves the stack up afterwards; E2E_BATCH_PG_PORT and
# E2E_BATCH_ANVIL_PORT move Postgres and anvil off 55432 and 8545;
# FOUNDRY_IMAGE overrides the digest-pinned foundry image. A failed run
# prints the stack's logs before tearing it down.
HUB_REPO_DIR ?= $(abspath $(CURDIR)/../x402-batch-settlement-rs)
E2E_BATCH_PG_PORT ?= 55432
E2E_BATCH_ANVIL_PORT ?= 8545
E2E_BATCH_HUB_ADMIN_TOKEN ?= e2e-admin-token
E2E_BATCH_HUB_FACILITATOR_TOKEN ?= e2e-facilitator-token
E2E_BATCH_COMPOSE := HUB_REPO_DIR=$(HUB_REPO_DIR) E2E_BATCH_PG_PORT=$(E2E_BATCH_PG_PORT) \
	E2E_BATCH_ANVIL_PORT=$(E2E_BATCH_ANVIL_PORT) E2E_BATCH_HUB_ADMIN_TOKEN=$(E2E_BATCH_HUB_ADMIN_TOKEN) \
	E2E_BATCH_HUB_FACILITATOR_TOKEN=$(E2E_BATCH_HUB_FACILITATOR_TOKEN) \
	docker compose -f $(CURDIR)/deploy/e2e-batch/compose.yaml
e2e-batch-up:
	test -f $(HUB_REPO_DIR)/crates/x402-batch-settlement-hub/Dockerfile || \
		{ echo "HUB_REPO_DIR=$(HUB_REPO_DIR) is not an x402-batch-settlement-rs checkout" >&2; exit 1; }
	$(E2E_BATCH_COMPOSE) up -d --build --wait || { $(E2E_BATCH_COMPOSE) logs --no-color; exit 1; }
e2e-batch-down:
	$(E2E_BATCH_COMPOSE) down -v
e2e-batch: e2e-batch-up
	status=0; \
	E2E_BATCH_RPC_URL=http://127.0.0.1:$(E2E_BATCH_ANVIL_PORT) E2E_BATCH_HUB_URL=http://127.0.0.1:8402 \
	E2E_BATCH_HUB_ADMIN_URL=http://127.0.0.1:8403 E2E_BATCH_HUB_ADMIN_TOKEN=$(E2E_BATCH_HUB_ADMIN_TOKEN) \
	E2E_BATCH_HUB_FACILITATOR_TOKEN=$(E2E_BATCH_HUB_FACILITATOR_TOKEN) \
	E2E_BATCH_DATABASE_URL="postgres://spendgate:spendgate@127.0.0.1:$(E2E_BATCH_PG_PORT)/spendgate?sslmode=disable" \
	E2E_BATCH_RESTART_CMD="$(E2E_BATCH_COMPOSE) restart hub" \
	go test -tags e2ebatch -count=1 -v -timeout 20m ./test/e2ebatch/ || status=$$?; \
	if [ $$status -ne 0 ]; then $(E2E_BATCH_COMPOSE) logs --no-color; fi; \
	if [ -z "$(E2E_BATCH_KEEP)" ]; then $(E2E_BATCH_COMPOSE) down -v; fi; \
	exit $$status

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

# Recompiles the official batch-settlement contracts (ADR-0007) from the
# committed self-contained solc input, writes the artifacts and ABI-only
# bindings, and fails unless the CREATE2 addresses are the canonical ones.
contracts-batch:
	docker run --rm --platform linux/amd64 -v $(CURDIR)/test/contracts/batch-settlement:/work $(SOLC_IMAGE) \
		--standard-json /work/solc-input.json > $(CURDIR)/test/contracts/batch-settlement/solc-output.json
	go run ./test/contracts/batch-settlement/extract test/contracts/batch-settlement/solc-output.json \
		test/contracts/batch-settlement internal/channels/bscontract
	rm -f test/contracts/batch-settlement/solc-output.json
	go run github.com/ethereum/go-ethereum/cmd/abigen@$(GETH_VERSION) \
		--abi internal/channels/bscontract/x402BatchSettlement.abi \
		--pkg bscontract --type BatchSettlement --out internal/channels/bscontract/bscontract.go
