package saga

import (
	"context"

	"github.com/atlaspay/platform/internal/common/logger"
)

// OrderPlacementData holds data for order placement saga
type OrderPlacementData struct {
	OrderID        string
	UserID         string
	Items          []OrderItem
	AmountCents    int64
	Currency       string
	PaymentMethod  string
	IdempotencyKey string
}

// OrderItem represents an order item
type OrderItem struct {
	SKU      string
	Quantity int
}

// OrderService interface for order operations
type OrderService interface {
	// BeginCheckout closes the cancellation window. It fails with a business
	// error if the customer cancelled first.
	BeginCheckout(ctx context.Context, orderID string) error
	ConfirmOrder(ctx context.Context, orderID string) error
	FailOrder(ctx context.Context, orderID string) error
}

// InventoryService interface for inventory operations
type InventoryService interface {
	ReserveStock(ctx context.Context, orderID string, items []OrderItem) error
	ReleaseStock(ctx context.Context, orderID string) error
	CommitStock(ctx context.Context, orderID string) error
}

// PaymentService interface for payment operations
type PaymentService interface {
	ProcessPayment(ctx context.Context, orderID, userID string, amountCents int64, currency, method, idempotencyKey string) error
}

// OrderPlacementSaga creates the order placement saga
func OrderPlacementSaga(
	orderSvc OrderService,
	inventorySvc InventoryService,
	paymentSvc PaymentService,
) *Saga {
	steps := []Step{
		{
			Name: "saga_init",
			Action: func(ctx context.Context, data interface{}) error {
				d := data.(map[string]interface{})
				initial := d["initial"].(OrderPlacementData)
				return orderSvc.BeginCheckout(ctx, initial.OrderID)
			},
			Compensation: func(ctx context.Context, data interface{}) error {
				d := data.(map[string]interface{})
				initial := d["initial"].(OrderPlacementData)
				logger.Warn(ctx).Str("order_id", initial.OrderID).Msg("compensating saga_init: marking order as failed")
				return orderSvc.FailOrder(ctx, initial.OrderID)
			},
		},
		{
			Name: "reserve_inventory",
			Action: func(ctx context.Context, data interface{}) error {
				d := data.(map[string]interface{})
				initial := d["initial"].(OrderPlacementData)

				logger.Info(ctx).
					Str("order_id", initial.OrderID).
					Msg("reserving inventory")

				return inventorySvc.ReserveStock(ctx, initial.OrderID, initial.Items)
			},
			Compensation: func(ctx context.Context, data interface{}) error {
				d := data.(map[string]interface{})
				initial := d["initial"].(OrderPlacementData)

				logger.Info(ctx).
					Str("order_id", initial.OrderID).
					Msg("releasing reserved inventory")

				return inventorySvc.ReleaseStock(ctx, initial.OrderID)
			},
		},
		{
			Name: "process_payment",
			Action: func(ctx context.Context, data interface{}) error {
				d := data.(map[string]interface{})
				initial := d["initial"].(OrderPlacementData)

				logger.Info(ctx).
					Str("order_id", initial.OrderID).
					Int64("amount_cents", initial.AmountCents).
					Msg("processing payment")

				return paymentSvc.ProcessPayment(
					ctx,
					initial.OrderID,
					initial.UserID,
					initial.AmountCents,
					initial.Currency,
					initial.PaymentMethod,
					initial.IdempotencyKey,
				)
			},
			// After a successful charge there is nothing to undo, only work to finish.
			Pivot: true,
		},
		{
			Name: "commit_inventory",
			Action: func(ctx context.Context, data interface{}) error {
				d := data.(map[string]interface{})
				initial := d["initial"].(OrderPlacementData)

				logger.Info(ctx).
					Str("order_id", initial.OrderID).
					Msg("committing inventory")

				return inventorySvc.CommitStock(ctx, initial.OrderID)
			},
		},
		{
			Name: "confirm_order",
			Action: func(ctx context.Context, data interface{}) error {
				d := data.(map[string]interface{})
				initial := d["initial"].(OrderPlacementData)

				logger.Info(ctx).
					Str("order_id", initial.OrderID).
					Msg("confirming order")

				return orderSvc.ConfirmOrder(ctx, initial.OrderID)
			},
		},
	}

	saga := NewSaga("order_placement", steps)
	return saga
}
