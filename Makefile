.PHONY: up down test lint build run contracts e2e

up:
	docker compose up -d --wait
down:
	docker compose down -v
build:
	go build -o bin/spendgate ./cmd/gateway
run:
	go run ./cmd/gateway
test:
	go test -race -count=1 ./...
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
