.PHONY: help up down build test test-race vet smoke logs

help: ## Show available targets
	@grep -E '^[a-z-]+:.*##' Makefile | awk -F ':.*## ' '{printf "  %-10s %s\n", $$1, $$2}'

up: ## Start the full stack (Postgres, Redis, Kafka, 4 Go services) and wait for health
	docker compose up -d --wait postgres redis zookeeper kafka
	docker compose exec -T kafka kafka-topics --bootstrap-server localhost:9092 --create --if-not-exists --topic atlaspay.orders --partitions 16 --replication-factor 1
	docker compose exec -T kafka kafka-topics --bootstrap-server localhost:9092 --create --if-not-exists --topic atlaspay.dlq --partitions 1 --replication-factor 1
	docker compose up -d --build --wait payment-service inventory-service order-service api-gateway

down: ## Stop the stack and delete its volumes
	docker compose down -v

build: ## Build all four service binaries
	go build ./cmd/...

test: ## Run unit tests
	go test ./...

test-race: ## Run unit tests with the race detector
	go test -race -count=1 ./...

vet: ## Run go vet and check gofmt
	go vet ./...
	test -z "$$(gofmt -l cmd internal pkg)"

smoke: ## Run every Compose failure-injection smoke workflow (needs Docker and pwsh)
	./scripts/smoke-all.sh

logs: ## Follow service logs
	docker compose logs -f api-gateway order-service payment-service inventory-service
