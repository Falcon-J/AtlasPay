package inventory

import (
	"context"
	"fmt"
	"sort"
)

// Reservation states. Only "reserved" can move, and it moves once.
const (
	ReservationReserved  = "reserved"
	ReservationCommitted = "committed"
	ReservationReleased  = "released"
)

// Store is the persistence the inventory service needs. *Repository is the
// PostgreSQL implementation; internal/sim has an in-memory one, and its
// conformance test holds both to the same behavior.
type Store interface {
	GetBySKU(ctx context.Context, sku string) (*InventoryItem, error)
	ReserveStock(ctx context.Context, orderID string, items []ReserveItemRequest) ([]*Reservation, error)
	ReleaseStock(ctx context.Context, orderID string) error
	CommitStock(ctx context.Context, orderID string) error
	GetReservationsByOrder(ctx context.Context, orderID string) ([]*Reservation, error)
	UpdateStock(ctx context.Context, sku string, quantity int) error
}

// StockError is a definite "no" from the stock tables: unknown SKU, too few
// units, or a reservation that was already released. Any other store error is
// an infrastructure problem and must not be reported as out of stock.
type StockError struct{ reason string }

func (e *StockError) Error() string { return e.reason }

// StockErrorf builds a StockError.
func StockErrorf(format string, args ...interface{}) error {
	return &StockError{reason: fmt.Sprintf(format, args...)}
}

// MergeLines sums repeated SKUs and sorts by SKU.
func MergeLines(items []ReserveItemRequest) []ReserveItemRequest {
	totals := make(map[string]int, len(items))
	for _, item := range items {
		totals[item.SKU] += item.Quantity
	}
	merged := make([]ReserveItemRequest, 0, len(totals))
	for sku, quantity := range totals {
		merged = append(merged, ReserveItemRequest{SKU: sku, Quantity: quantity})
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].SKU < merged[j].SKU })
	return merged
}
