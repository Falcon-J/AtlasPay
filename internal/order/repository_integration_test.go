package order

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/atlaspay/platform/internal/common/database"
	apperrors "github.com/atlaspay/platform/internal/common/errors"
	"github.com/atlaspay/platform/internal/inventory"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRepositoryClaimSagaLease(t *testing.T) {
	if os.Getenv("ATLASPAY_INTEGRATION") != "1" {
		t.Skip("set ATLASPAY_INTEGRATION=1 to run against PostgreSQL")
	}

	ctx := context.Background()
	dbURL := os.Getenv("ATLASPAY_TEST_DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://atlaspay:atlaspay_secret@postgres:5432/atlaspay?sslmode=disable"
	}
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		t.Fatal(err)
	}

	orderID := "claim-test-" + uuid.New().String()
	defer pool.Exec(ctx, "DELETE FROM saga_claims WHERE order_id = $1", orderID)

	repo := NewRepository(pool)
	claimed, err := repo.ClaimSaga(ctx, orderID, "event-a")
	if err != nil || !claimed {
		t.Fatalf("first event should claim order: claimed=%v err=%v", claimed, err)
	}

	claimed, err = repo.ClaimSaga(ctx, orderID, "event-a")
	if err != nil || !claimed {
		t.Fatalf("same event retry should refresh claim: claimed=%v err=%v", claimed, err)
	}

	claimed, err = repo.ClaimSaga(ctx, orderID, "event-b")
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Fatal("different event must not claim an active order")
	}

	if _, err := pool.Exec(ctx, `UPDATE saga_claims SET lease_expires_at = $2 WHERE order_id = $1`, orderID, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	claimed, err = repo.ClaimSaga(ctx, orderID, "event-b")
	if err != nil || !claimed {
		t.Fatalf("expired claim should be reclaimable: claimed=%v err=%v", claimed, err)
	}
}

// A client that retries while its first request is still running must get the
// same order back, not a second one.
func TestConcurrentRetriesCreateOneOrder(t *testing.T) {
	if os.Getenv("ATLASPAY_INTEGRATION") != "1" {
		t.Skip("set ATLASPAY_INTEGRATION=1 to run against PostgreSQL")
	}
	ctx := context.Background()
	dbURL := os.Getenv("ATLASPAY_TEST_DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://atlaspay:atlaspay_secret@postgres:5432/atlaspay?sslmode=disable"
	}
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := database.ApplyMigrations(ctx, pool, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	user := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, email, password_hash, first_name, last_name) VALUES ($1, $1, 'x', 'a', 'b')`, user); err != nil {
		t.Fatal(err)
	}

	service := NewServiceWithKafka(NewRepository(pool), fixedPrice{}, nil, nil, true)
	ids := make(chan string, 64)
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			placed, err := service.CreateOrder(ctx, user, &CreateOrderRequest{
				IdempotencyKey: "checkout-1", Items: []CreateOrderItemRequest{{SKU: "A", Quantity: 1}},
			})
			if err != nil {
				t.Error(err)
				return
			}
			ids <- placed.ID
		}()
	}
	wg.Wait()
	close(ids)
	first := <-ids
	for id := range ids {
		if id != first {
			t.Fatalf("one purchase created orders %s and %s", first, id)
		}
	}
	var orders, outbox int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM orders WHERE user_id = $1), (SELECT count(*) FROM outbox_events WHERE aggregate_id = $2)`, user, first).Scan(&orders, &outbox); err != nil {
		t.Fatal(err)
	}
	if orders != 1 || outbox != 1 {
		t.Fatalf("orders=%d outbox events=%d, want 1 and 1", orders, outbox)
	}

	_, err = service.CreateOrder(ctx, user, &CreateOrderRequest{IdempotencyKey: "checkout-1", Items: []CreateOrderItemRequest{{SKU: "A", Quantity: 2}}})
	var appErr *apperrors.AppError
	if !errors.As(err, &appErr) || appErr.Code != 409 {
		t.Fatalf("err=%v; reusing a key for a different basket must be a conflict", err)
	}
}

type fixedPrice struct{ InventoryPort }

func (fixedPrice) GetItem(_ context.Context, sku string) (*inventory.InventoryItem, error) {
	return &inventory.InventoryItem{SKU: sku, Name: sku, UnitPriceCents: 100}, nil
}
