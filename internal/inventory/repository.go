//go:build !js

package inventory

import (
	"context"
	"time"

	"github.com/atlaspay/platform/internal/common/cache"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	inventoryCachePrefix = "inventory:"
	inventoryCacheTTL    = 1 * time.Minute // Short TTL for inventory
)

// Repository handles inventory data persistence
type Repository struct {
	db    *pgxpool.Pool
	cache *cache.RedisCache
}

// NewRepository creates a new inventory repository
func NewRepository(db *pgxpool.Pool, cache *cache.RedisCache) *Repository {
	return &Repository{db: db, cache: cache}
}

// GetBySKU retrieves inventory item by SKU with caching
func (r *Repository) GetBySKU(ctx context.Context, sku string) (*InventoryItem, error) {
	// Try cache first
	if r.cache != nil {
		var item InventoryItem
		if err := r.cache.Get(ctx, inventoryCachePrefix+sku, &item); err == nil {
			return &item, nil
		}
	}

	// Cache miss - query DB
	item := &InventoryItem{}
	err := r.db.QueryRow(ctx, `
		SELECT id, sku, name, description, quantity, reserved_qty, unit_price_cents, version, created_at, updated_at
		FROM inventory WHERE sku = $1
	`, sku).Scan(&item.ID, &item.SKU, &item.Name, &item.Description, &item.Quantity, &item.ReservedQty, &item.UnitPriceCents, &item.Version, &item.CreatedAt, &item.UpdatedAt)

	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	// Cache for next time
	r.cacheItem(ctx, item)
	return item, nil
}

// ReserveStock holds stock for every line of an order in one transaction.
//
// Rows are locked in SKU order. Two orders for the same pair of SKUs would
// otherwise lock them in opposite order and deadlock. Repeated lines for a SKU
// are merged first, because there is one reservation row per (order, SKU).
func (r *Repository) ReserveStock(ctx context.Context, orderID string, items []ReserveItemRequest) ([]*Reservation, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var reservations []*Reservation
	for _, want := range MergeLines(items) {
		var available int
		err := tx.QueryRow(ctx, `
			SELECT quantity - reserved_qty FROM inventory WHERE sku = $1 FOR UPDATE
		`, want.SKU).Scan(&available)
		if err == pgx.ErrNoRows {
			return nil, StockErrorf("item %s not found", want.SKU)
		}
		if err != nil {
			return nil, err
		}

		// A redelivered event must not reserve the same SKU twice. The row
		// lock above serializes this check; the unique index backs it up.
		existing := &Reservation{OrderID: orderID, SKU: want.SKU}
		err = tx.QueryRow(ctx, `
			SELECT id, quantity, status, expires_at, created_at FROM reservations
			WHERE order_id = $1 AND sku = $2
		`, orderID, want.SKU).Scan(&existing.ID, &existing.Quantity, &existing.Status, &existing.ExpiresAt, &existing.CreatedAt)
		if err == nil {
			if existing.Status == ReservationReleased {
				return nil, StockErrorf("reservation for %s was already released", want.SKU)
			}
			reservations = append(reservations, existing)
			continue
		}
		if err != pgx.ErrNoRows {
			return nil, err
		}

		if available < want.Quantity {
			return nil, StockErrorf("insufficient stock for %s: available=%d, requested=%d", want.SKU, available, want.Quantity)
		}

		if _, err := tx.Exec(ctx, `
			UPDATE inventory
			SET reserved_qty = reserved_qty + $1, version = version + 1, updated_at = $2
			WHERE sku = $3
		`, want.Quantity, time.Now(), want.SKU); err != nil {
			return nil, err
		}

		reservation := &Reservation{
			ID:        uuid.New().String(),
			OrderID:   orderID,
			SKU:       want.SKU,
			Quantity:  want.Quantity,
			Status:    ReservationReserved,
			ExpiresAt: time.Now().Add(15 * time.Minute),
			CreatedAt: time.Now(),
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO reservations (id, order_id, sku, quantity, status, expires_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
		`, reservation.ID, reservation.OrderID, reservation.SKU, reservation.Quantity, reservation.Status, reservation.ExpiresAt, reservation.CreatedAt); err != nil {
			return nil, err
		}
		reservations = append(reservations, reservation)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	for _, reservation := range reservations {
		r.invalidateCache(ctx, reservation.SKU)
	}
	return reservations, nil
}

// ReleaseStock returns an order's held stock. Calling it again is a no-op.
func (r *Repository) ReleaseStock(ctx context.Context, orderID string) error {
	return r.settle(ctx, orderID, ReservationReleased, `reserved_qty = i.reserved_qty - s.quantity`)
}

// CommitStock deducts an order's held stock after payment. Calling it again is
// a no-op.
func (r *Repository) CommitStock(ctx context.Context, orderID string) error {
	return r.settle(ctx, orderID, ReservationCommitted, `quantity = i.quantity - s.quantity, reserved_qty = i.reserved_qty - s.quantity`)
}

// settle moves an order's reservations out of "reserved" and applies the
// matching stock change. The status change is the compare-and-set: stock moves
// only for rows this call transitioned, so two workers running the same saga
// cannot deduct twice. set is a constant SQL fragment from the callers above.
func (r *Repository) settle(ctx context.Context, orderID, status, set string) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Take inventory locks in the same order as ReserveStock.
	if _, err := tx.Exec(ctx, `
		SELECT 1 FROM inventory
		WHERE sku IN (SELECT sku FROM reservations WHERE order_id = $1)
		ORDER BY sku FOR UPDATE
	`, orderID); err != nil {
		return err
	}

	rows, err := tx.Query(ctx, `
		WITH s AS (
			UPDATE reservations SET status = $2
			WHERE order_id = $1 AND status = 'reserved'
			RETURNING sku, quantity
		)
		UPDATE inventory AS i
		SET `+set+`, updated_at = $3
		FROM s WHERE i.sku = s.sku
		RETURNING i.sku
	`, orderID, status, time.Now())
	if err != nil {
		return err
	}
	skus, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	for _, sku := range skus {
		r.invalidateCache(ctx, sku)
	}
	return nil
}

// GetReservationsByOrder retrieves reservations for an order
func (r *Repository) GetReservationsByOrder(ctx context.Context, orderID string) ([]*Reservation, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, order_id, sku, quantity, status, expires_at, created_at
		FROM reservations WHERE order_id = $1
	`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var reservations []*Reservation
	for rows.Next() {
		res := &Reservation{}
		if err := rows.Scan(&res.ID, &res.OrderID, &res.SKU, &res.Quantity, &res.Status, &res.ExpiresAt, &res.CreatedAt); err != nil {
			return nil, err
		}
		reservations = append(reservations, res)
	}
	return reservations, nil
}

func (r *Repository) cacheItem(ctx context.Context, item *InventoryItem) {
	if r.cache != nil {
		r.cache.Set(ctx, inventoryCachePrefix+item.SKU, item, inventoryCacheTTL)
	}
}

func (r *Repository) invalidateCache(ctx context.Context, sku string) {
	if r.cache != nil {
		r.cache.Delete(ctx, inventoryCachePrefix+sku)
	}
}

// UpdateStock adds stock to an existing SKU.
func (r *Repository) UpdateStock(ctx context.Context, sku string, quantity int) error {
	result, err := r.db.Exec(ctx, `
		UPDATE inventory SET quantity = quantity + $2, updated_at = $3 WHERE sku = $1
	`, sku, quantity, time.Now())
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return StockErrorf("item %s not found", sku)
	}
	r.invalidateCache(ctx, sku)
	return nil
}

var _ Store = (*Repository)(nil)
