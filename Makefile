.PHONY: help up down build test test-race sim wasm vet smoke logs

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

sim: ## Run checkout through 100,000 fault schedules (change with SEEDS=n)
	go test ./internal/sim -run 'TestNoScheduleBreaksCheckout|TestRemovingAnySafeguardIsCaught' -count=1 -v -args -seeds=$(or $(SEEDS),100000)

wasm: ## Rebuild the simulator the website runs (pinned Go, so the output is reproducible)
	CGO_ENABLED=0 GOTOOLCHAIN=go1.25.14 GOOS=js GOARCH=wasm go build -trimpath -buildvcs=false -ldflags='-s -w' -o web/sim.wasm ./cmd/simlab

vet: ## Run go vet and check gofmt
	go vet ./...
	test -z "$$(gofmt -l cmd internal pkg)"

smoke: ## Run every Compose failure-injection smoke workflow (needs Docker and pwsh)
	./scripts/smoke-all.sh

logs: ## Follow service logs
	docker compose logs -f api-gateway order-service payment-service inventory-service
