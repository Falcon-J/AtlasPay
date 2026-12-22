package sim

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/atlaspay/platform/internal/common/database"
	"github.com/atlaspay/platform/internal/common/saga"
	"github.com/atlaspay/platform/internal/inventory"
	"github.com/atlaspay/platform/internal/order"
	"github.com/atlaspay/platform/internal/payment"
	"github.com/atlaspay/platform/pkg/events"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The simulator is only as good as its model of PostgreSQL. These assertions
// run against the in-memory stores always, and against the real repositories
// when ATLASPAY_INTEGRATION=1.

type backend struct {
	orders    order.Store
	inventory inventory.Store
	payments  payment.Store
	user      string
	addSKU    func(t *testing.T, quantity int) string
	// age moves an order's lease and publish time into the past.
	age func(t *testing.T, orderID string, by time.Duration)
}

func eachBackend(t *testing.T, test func(t *testing.T, b backend)) {
	t.Run("model", func(t *testing.T) { test(t, modelBackend()) })
	t.Run("postgres", func(t *testing.T) { test(t, postgresBackend(t)) })
}

func modelBackend() backend {
	hook := func(context.Context, string) error { return nil }
	now := time.Now()
	orders := newOrderStore(func() time.Time { return now }, hook)
	inv := newInventoryStore(hook)
	return backend{
		orders: orders, inventory: inv, payments: &paymentStore{hook: hook, newID: uuid.NewString}, user: "user",
		addSKU: func(_ *testing.T, quantity int) string {
			name := uuid.NewString()
			inv.items[name] = &inventory.InventoryItem{SKU: name, Quantity: quantity}
			return name
		},
		age: func(_ *testing.T, _ string, by time.Duration) { now = now.Add(by) },
	}
}

func postgresBackend(t *testing.T) backend {
	pool := postgres(t)
	ctx := context.Background()
	exec := func(t *testing.T, sql string, args ...interface{}) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	user := uuid.NewString()
	exec(t, `INSERT INTO users (id, email, password_hash, first_name, last_name) VALUES ($1, $1, 'x', 'a', 'b')`, user)
	return backend{
		orders: order.NewRepository(pool), inventory: inventory.NewRepository(pool, nil), payments: payment.NewRepository(pool), user: user,
		addSKU: func(t *testing.T, quantity int) string {
			name := uuid.NewString()
			exec(t, `INSERT INTO inventory (id, sku, name, description, quantity, unit_price_cents) VALUES ($1, $1, 'x', '', $2, 100)`, name, quantity)
			return name
		},
		age: func(t *testing.T, orderID string, by time.Duration) {
			exec(t, `UPDATE saga_claims SET lease_expires_at = lease_expires_at - $2::interval WHERE order_id = $1`, orderID, by)
			exec(t, `UPDATE outbox_events SET published_at = published_at - $2::interval, claimed_at = claimed_at - $2::interval WHERE aggregate_id = $1`, orderID, by)
		},
	}
}

func postgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if os.Getenv("ATLASPAY_INTEGRATION") != "1" {
		t.Skip("set ATLASPAY_INTEGRATION=1 to run against PostgreSQL")
	}
	url := os.Getenv("ATLASPAY_TEST_DATABASE_URL")
	if url == "" {
		url = "postgres://atlaspay:atlaspay_secret@postgres:5432/atlaspay?sslmode=disable"
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := database.ApplyMigrations(context.Background(), pool, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	return pool
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func place(t *testing.T, b backend, key, hash string) *order.Order {
	t.Helper()
	o := &order.Order{ID: uuid.NewString(), UserID: b.user, Currency: "USD", TotalCents: 100, IdempotencyKey: key, RequestHash: hash,
		Items: []order.OrderItem{{SKU: "x", Name: "x", Quantity: 1, UnitPriceCents: 100, TotalCents: 100}}}
	event := must[*events.Event](t)(events.NewEvent(events.OrderCreated, o.ID, o.ID, events.OrderCreatedPayload{OrderID: o.ID}))
	return must[*order.Order](t)(b.orders.Create(context.Background(), o, event))
}

func TestStoresAgreeOnOrders(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		ctx := context.Background()
		first := place(t, b, "key", "basket-a")
		again := place(t, b, "key", "basket-b")
		if again.ID != first.ID || again.RequestHash != "basket-a" || len(again.Items) != 1 {
			t.Fatalf("a reused key must return the original order, got %+v", again)
		}
		if place(t, b, "", "").ID == place(t, b, "", "").ID {
			t.Fatal("orders without a key must stay separate")
		}

		move := func(from, to order.OrderStatus) bool {
			return must[bool](t)(b.orders.Transition(ctx, first.ID, []order.OrderStatus{from}, to))
		}
		if !move(order.StatusPending, order.StatusProcessing) {
			t.Fatal("pending order should start processing")
		}
		if move(order.StatusPending, order.StatusCancelled) {
			t.Fatal("cancel must lose once processing has started")
		}
		if got := must[*order.Order](t)(b.orders.GetByID(ctx, first.ID)); got.Status != order.StatusProcessing {
			t.Fatalf("status = %s", got.Status)
		}
	})
}

func TestStoresAgreeOnSagaClaims(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		ctx := context.Background()
		id := place(t, b, "", "").ID
		claim := func(event string) bool { return must[bool](t)(b.orders.ClaimSaga(ctx, id, event)) }
		if !claim("a") || !claim("a") {
			t.Fatal("the same event must be able to resume its saga")
		}
		if claim("b") {
			t.Fatal("another event must not take an active saga")
		}
		b.age(t, id, 3*time.Minute)
		if !claim("b") {
			t.Fatal("an expired lease must be claimable")
		}

		observe := func(status saga.SagaStatus) {
			s := &saga.Saga{ID: id, Status: status, StepLogs: []saga.StepLog{{StepName: string(status), Status: saga.StepCompleted}}}
			if err := b.orders.Observe(ctx, s); err != nil {
				t.Fatal(err)
			}
		}
		observe(saga.SagaCompleted)
		observe(saga.SagaRunning) // a second worker reporting late
		got, _, err := b.orders.GetPersistedSaga(ctx, id)
		if err != nil || got.Status != saga.SagaCompleted {
			t.Fatalf("finished saga was reopened: %+v err=%v", got, err)
		}
		if claim("b") {
			t.Fatal("a finished saga must not be claimable")
		}
	})
}

func TestStoresAgreeOnRecovery(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		ctx := context.Background()
		publish := func(id string) {
			for _, e := range must[[]order.OutboxEvent](t)(b.orders.ClaimPendingOutbox(ctx, 1000)) {
				if err := b.orders.MarkOutboxPublished(ctx, e.ID); err != nil {
					t.Fatal(err)
				}
			}
		}
		requeued := func() int64 { return must[int64](t)(b.orders.RequeueStalledSagas(ctx)) }
		requeued()

		id := place(t, b, "", "").ID
		publish(id)
		b.age(t, id, 3*time.Minute)
		if n := requeued(); n != 0 {
			t.Fatalf("requeued %d; a short queue delay is not a stall", n)
		}
		b.age(t, id, 8*time.Minute)
		if n := requeued(); n != 1 {
			t.Fatalf("requeued %d; an order no worker ever claimed must be recovered", n)
		}

		publish(id)
		must[bool](t)(b.orders.ClaimSaga(ctx, id, "a"))
		if n := requeued(); n != 0 {
			t.Fatalf("requeued %d while a worker holds the lease", n)
		}
		b.age(t, id, 3*time.Minute)
		if n := requeued(); n != 1 {
			t.Fatalf("requeued %d; an abandoned saga must be recovered", n)
		}
	})
}

func TestStoresAgreeOnStock(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		ctx := context.Background()
		sku := b.addSKU(t, 5)
		expect := func(quantity, reserved int) {
			t.Helper()
			item := must[*inventory.InventoryItem](t)(b.inventory.GetBySKU(ctx, sku))
			if item.Quantity != quantity || item.ReservedQty != reserved {
				t.Fatalf("quantity=%d reserved=%d, want %d and %d", item.Quantity, item.ReservedQty, quantity, reserved)
			}
		}
		lines := func(quantities ...int) (items []inventory.ReserveItemRequest) {
			for _, q := range quantities {
				items = append(items, inventory.ReserveItemRequest{SKU: sku, Quantity: q})
			}
			return items
		}
		a, c := uuid.NewString(), uuid.NewString()
		for i := 0; i < 2; i++ { // the second call is a redelivery
			must[[]*inventory.Reservation](t)(b.inventory.ReserveStock(ctx, a, lines(1, 2)))
			expect(5, 3)
		}
		_, err := b.inventory.ReserveStock(ctx, c, lines(3))
		var stockErr *inventory.StockError
		if !errors.As(err, &stockErr) {
			t.Fatalf("err=%v, want a StockError", err)
		}
		for i := 0; i < 2; i++ {
			if err := b.inventory.CommitStock(ctx, a); err != nil {
				t.Fatal(err)
			}
			expect(2, 0)
		}
		if err := b.inventory.ReleaseStock(ctx, a); err != nil {
			t.Fatal(err)
		}
		expect(2, 0) // sold stock cannot be released

		must[[]*inventory.Reservation](t)(b.inventory.ReserveStock(ctx, c, lines(2)))
		if err := b.inventory.ReleaseStock(ctx, c); err != nil {
			t.Fatal(err)
		}
		expect(2, 0)
		if _, err := b.inventory.ReserveStock(ctx, c, lines(2)); !errors.As(err, &stockErr) {
			t.Fatalf("err=%v; a released order must not reserve again", err)
		}
	})
}

func TestStoresAgreeOnPayments(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		ctx := context.Background()
		key := uuid.NewString()
		p := payment.Payment{OrderID: place(t, b, "", "").ID, UserID: b.user, AmountCents: 100, Currency: "USD", PaymentMethod: "card", IdempotencyKey: key}
		first, second := p, p
		if !must[bool](t)(b.payments.CreateIfAbsent(ctx, &first)) || must[bool](t)(b.payments.CreateIfAbsent(ctx, &second)) {
			t.Fatal("only the first insert for a key may win")
		}
		if !must[bool](t)(b.payments.Transition(ctx, first.ID, payment.PaymentProcessing, payment.PaymentCompleted, "")) ||
			must[bool](t)(b.payments.Transition(ctx, first.ID, payment.PaymentProcessing, payment.PaymentFailed, "")) {
			t.Fatal("only the first transition may win")
		}
		got, err := b.payments.GetByIdempotencyKey(ctx, key)
		if err != nil || got == nil || got.ID != first.ID || got.Status != payment.PaymentCompleted {
			t.Fatalf("payment = %+v err=%v", got, err)
		}
	})
}
