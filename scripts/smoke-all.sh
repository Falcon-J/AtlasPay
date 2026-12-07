#!/usr/bin/env bash
# Runs the same Compose smoke suite as CI against a fresh local stack.
# Requires Docker and PowerShell 7 (pwsh). Usage: ./scripts/smoke-all.sh
set -euo pipefail
cd "$(dirname "$0")/.."

docker compose up -d --wait postgres redis zookeeper kafka
for TOPIC in atlaspay.orders atlaspay.dlq; do
  PARTITIONS=1; [ "$TOPIC" = "atlaspay.orders" ] && PARTITIONS=16
  docker compose exec -T kafka kafka-topics --bootstrap-server localhost:9092 \
    --create --if-not-exists --topic "$TOPIC" --partitions "$PARTITIONS" --replication-factor 1
done
docker compose up -d --build --wait payment-service inventory-service order-service api-gateway

for i in $(seq 1 45); do
  curl -fsS http://localhost:8080/health/ready >/dev/null && break
  sleep 2
done

for SCRIPT in \
  payment-service-contract-smoke inventory-service-contract-smoke order-service-contract-smoke \
  security-boundary-smoke dlq-smoke demo-smoke duplicate-event-smoke \
  outbox-recovery-smoke saga-restart-smoke saga-crash-replay-smoke; do
  echo "=== $SCRIPT ==="
  pwsh -NoProfile -File "./scripts/$SCRIPT.ps1"
done
echo "All smoke workflows passed."
