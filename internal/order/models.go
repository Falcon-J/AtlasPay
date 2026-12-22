package order

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"time"
)

// OrderStatus represents order state machine states
type OrderStatus string

const (
	StatusPending OrderStatus = "pending"
	// StatusProcessing means a worker has started checkout. The customer can
	// no longer cancel, because the card may already have been charged.
	StatusProcessing OrderStatus = "processing"
	StatusConfirmed  OrderStatus = "confirmed"
	StatusPaid       OrderStatus = "paid"
	StatusShipped    OrderStatus = "shipped"
	StatusDelivered  OrderStatus = "delivered"
	StatusCancelled  OrderStatus = "cancelled"
	StatusFailed     OrderStatus = "failed"
)

// Order represents an order in the system
type Order struct {
	ID         string      `json:"id" db:"id"`
	UserID     string      `json:"user_id" db:"user_id"`
	Status     OrderStatus `json:"status" db:"status"`
	TotalCents int64       `json:"total_cents" db:"total_cents"`
	Currency   string      `json:"currency" db:"currency"`
	Items      []OrderItem `json:"items" db:"-"`
	CreatedAt  time.Time   `json:"created_at" db:"created_at"`
	UpdatedAt  time.Time   `json:"updated_at" db:"updated_at"`

	IdempotencyKey string `json:"-" db:"idempotency_key"`
	RequestHash    string `json:"-" db:"request_hash"`
}

// OrderItem represents an item in an order
type OrderItem struct {
	ID             string `json:"id" db:"id"`
	OrderID        string `json:"order_id" db:"order_id"`
	SKU            string `json:"sku" db:"sku"`
	Name           string `json:"name" db:"name"`
	Quantity       int    `json:"quantity" db:"quantity"`
	UnitPriceCents int64  `json:"unit_price_cents" db:"unit_price_cents"`
	TotalCents     int64  `json:"total_cents" db:"total_cents"`
}

// CreateOrderRequest represents order creation request
type CreateOrderRequest struct {
	Items []CreateOrderItemRequest `json:"items" validate:"required,min=1"`
	// IdempotencyKey comes from the Idempotency-Key header. Repeating a request
	// with the same key returns the original order.
	IdempotencyKey string `json:"-"`
}

// CreateOrderItemRequest represents an item in order creation
type CreateOrderItemRequest struct {
	SKU      string `json:"sku" validate:"required"`
	Quantity int    `json:"quantity" validate:"required,min=1"`
}

// OrderResponse represents order API response
type OrderResponse struct {
	Order *Order `json:"order"`
}

// OrderListResponse represents order list API response
type OrderListResponse struct {
	Orders     []*Order `json:"orders"`
	TotalCount int64    `json:"total_count"`
	Page       int      `json:"page"`
	PageSize   int      `json:"page_size"`
}

// OrderFilter represents order filtering options
type OrderFilter struct {
	UserID   string
	Status   OrderStatus
	Page     int
	PageSize int
}

// MaxLineQuantity bounds one line so totals stay far from integer overflow.
const MaxLineQuantity = 10000

// merged sums repeated SKUs, keeping first-seen order.
func (r *CreateOrderRequest) merged() []CreateOrderItemRequest {
	index := make(map[string]int, len(r.Items))
	lines := make([]CreateOrderItemRequest, 0, len(r.Items))
	for _, item := range r.Items {
		if i, seen := index[item.SKU]; seen {
			lines[i].Quantity += item.Quantity
			continue
		}
		index[item.SKU] = len(lines)
		lines = append(lines, item)
	}
	return lines
}

// hashLines identifies a basket regardless of line order.
func hashLines(lines []CreateOrderItemRequest) string {
	sorted := append([]CreateOrderItemRequest(nil), lines...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].SKU < sorted[j].SKU })
	h := sha256.New()
	for _, line := range sorted {
		fmt.Fprintf(h, "%q %d\n", line.SKU, line.Quantity)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// CalculateTotal recomputes every line total and the order total in integer
// minor units, so totals are exact and never drift through float rounding.
func (o *Order) CalculateTotal() {
	var total int64
	for i := range o.Items {
		o.Items[i].TotalCents = o.Items[i].UnitPriceCents * int64(o.Items[i].Quantity)
		total += o.Items[i].TotalCents
	}
	o.TotalCents = total
}
