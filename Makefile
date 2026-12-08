.PHONY: up down test lint build run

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
lint:
	go vet ./...
	golangci-lint run
