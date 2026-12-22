package inventory

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/atlaspay/platform/internal/common/database"
	"github.com/atlaspay/platform/internal/common/saga"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func integrationRepo(t *testing.T) (*Repository, func(quantity int) string) {
	t.Helper()
	if os.Getenv("ATLASPAY_INTEGRATION") != "1" {
		t.Skip("set ATLASPAY_INTEGRATION=1 to run against PostgreSQL")
	}
	url := os.Getenv("ATLASPAY_TEST_DATABASE_URL")
	if url == "" {
		url = "postgres://atlaspay:atlaspay_secret@postgres:5432/atlaspay?sslmode=disable"
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 20
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := database.ApplyMigrations(context.Background(), pool, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	return NewRepository(pool, nil), func(quantity int) string {
		sku := uuid.NewString()
		if _, err := pool.Exec(context.Background(), `INSERT INTO inventory (id, sku, name, description, quantity, unit_price_cents) VALUES ($1, $1, 'x', '', $2, 100)`, sku, quantity); err != nil {
			t.Fatal(err)
		}
		return sku
	}
}

// Orders that list the same two SKUs in opposite order used to deadlock, and
// the deadlock was then reported to customers as "insufficient stock".
func TestOppositeLineOrderDoesNotDeadlock(t *testing.T) {
	repo, addSKU := integrationRepo(t)
	service := NewService(repo)
	a, b := addSKU(1000), addSKU(1000)

	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for i := 0; i < 200; i++ {
		items := []saga.OrderItem{{SKU: a, Quantity: 1}, {SKU: b, Quantity: 1}}
		if i%2 == 0 {
			items[0], items[1] = items[1], items[0]
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- service.ReserveStock(context.Background(), uuid.NewString(), items)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("reservation failed with 1000 units in stock: %v", err)
		}
	}
}

// After a Kafka rebalance two workers can commit the same order at once.
func TestConcurrentCommitsDeductOnce(t *testing.T) {
	repo, addSKU := integrationRepo(t)
	ctx := context.Background()
	for round := 0; round < 20; round++ {
		sku, orderID := addSKU(100), uuid.NewString()
		for order, quantity := range map[string]int{orderID: 1, uuid.NewString(): 9} {
			if _, err := repo.ReserveStock(ctx, order, []ReserveItemRequest{{SKU: sku, Quantity: quantity}}); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := repo.CommitStock(ctx, orderID); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		item, err := repo.GetBySKU(ctx, sku)
		if err != nil {
			t.Fatal(err)
		}
		if item.Quantity != 99 || item.ReservedQty != 9 {
			t.Fatalf("round %d: quantity=%d reserved=%d, want 99 and 9", round, item.Quantity, item.ReservedQty)
		}
	}
}
