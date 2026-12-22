//go:build !js

package order

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/atlaspay/platform/internal/common/saga"
	"github.com/atlaspay/platform/pkg/events"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Repository handles order data persistence. Orders are not cached: the status
// column drives checkout, and a stale status is worse than a primary-key read.
type Repository struct {
	db *pgxpool.Pool
}

// NewRepository creates a new order repository
func NewRepository(db *pgxpool.Pool) *Repository {
	return &Repository{db: db}
}

const orderColumns = `id, user_id, status, total_cents, currency, COALESCE(idempotency_key, ''), COALESCE(request_hash, ''), created_at, updated_at`

func scanOrder(row pgx.Row) (*Order, error) {
	o := &Order{}
	err := row.Scan(&o.ID, &o.UserID, &o.Status, &o.TotalCents, &o.Currency, &o.IdempotencyKey, &o.RequestHash, &o.CreatedAt, &o.UpdatedAt)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return o, nil
}

// Create stores an order, its items and, when provided, its outbox event in
// one transaction. If the user already used the idempotency key, nothing is
// written and the original order is returned instead.
func (r *Repository) Create(ctx context.Context, order *Order, event *events.Event) (*Order, error) {
	if order.ID == "" {
		order.ID = uuid.New().String()
	}
	order.Status = StatusPending
	order.CreatedAt = time.Now()
	order.UpdatedAt = order.CreatedAt

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// A concurrent request with the same key blocks here until the first one
	// commits, then inserts nothing. NULL keys never conflict.
	result, err := tx.Exec(ctx, `
		INSERT INTO orders (id, user_id, status, total_cents, currency, idempotency_key, request_hash, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), NULLIF($7, ''), $8, $9)
		ON CONFLICT (user_id, idempotency_key) DO NOTHING
	`, order.ID, order.UserID, order.Status, order.TotalCents, order.Currency, order.IdempotencyKey, order.RequestHash, order.CreatedAt, order.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if result.RowsAffected() == 0 {
		original, err := scanOrder(tx.QueryRow(ctx, `
			SELECT `+orderColumns+` FROM orders WHERE user_id = $1 AND idempotency_key = $2
		`, order.UserID, order.IdempotencyKey))
		if err != nil {
			return nil, err
		}
		if original == nil {
			return nil, fmt.Errorf("order for idempotency key disappeared")
		}
		original.Items, err = getOrderItems(ctx, tx, original.ID)
		return original, err
	}

	for i := range order.Items {
		item := &order.Items[i]
		item.ID = uuid.New().String()
		item.OrderID = order.ID
		if _, err := tx.Exec(ctx, `
			INSERT INTO order_items (id, order_id, sku, name, quantity, unit_price_cents, total_cents)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
		`, item.ID, item.OrderID, item.SKU, item.Name, item.Quantity, item.UnitPriceCents, item.TotalCents); err != nil {
			return nil, err
		}
	}

	if event != nil {
		payload, err := json.Marshal(event)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO outbox_events (id, topic, event_type, aggregate_id, payload, created_at)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, event.ID, events.TopicOrders, event.Type, event.AggregateID, payload, time.Now()); err != nil {
			return nil, err
		}
	}

	return order, tx.Commit(ctx)
}

// ClaimPendingOutbox leases a batch so multiple application instances do not
// publish the same event concurrently. A stale lease is reclaimable after a
// publisher crash.
func (r *Repository) ClaimPendingOutbox(ctx context.Context, limit int) ([]OutboxEvent, error) {
	rows, err := r.db.Query(ctx, `
		WITH candidates AS (
			SELECT id
			FROM outbox_events
			WHERE published_at IS NULL
			  AND (claimed_at IS NULL OR claimed_at < CURRENT_TIMESTAMP - INTERVAL '1 minute')
			ORDER BY created_at
			FOR UPDATE SKIP LOCKED
			LIMIT $1
		)
		UPDATE outbox_events AS outbox
		SET claimed_at = CURRENT_TIMESTAMP,
		    attempts = outbox.attempts + 1
		FROM candidates
		WHERE outbox.id = candidates.id
		RETURNING outbox.id, outbox.topic, outbox.payload
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var eventsToPublish []OutboxEvent
	for rows.Next() {
		var event OutboxEvent
		if err := rows.Scan(&event.ID, &event.Topic, &event.Payload); err != nil {
			return nil, err
		}
		eventsToPublish = append(eventsToPublish, event)
	}
	return eventsToPublish, rows.Err()
}

func (r *Repository) MarkOutboxPublished(ctx context.Context, id string) error {
	_, err := r.db.Exec(ctx, `
		UPDATE outbox_events
		SET published_at = CURRENT_TIMESTAMP, claimed_at = NULL, last_error = NULL
		WHERE id = $1
	`, id)
	return err
}

func (r *Repository) MarkOutboxFailed(ctx context.Context, id string, publishErr error) error {
	_, err := r.db.Exec(ctx, `
		UPDATE outbox_events
		SET claimed_at = NULL, last_error = $2
		WHERE id = $1
	`, id, publishErr.Error())
	return err
}

// ClaimSaga leases one order for one event. A retry of the same Kafka event
// refreshes its lease; a different replay is ignored while the original saga
// is active. Expired leases are reclaimable after a worker crash. A finished
// saga can never be claimed again.
func (r *Repository) ClaimSaga(ctx context.Context, orderID, eventID string) (bool, error) {
	var claimedOrderID string
	err := r.db.QueryRow(ctx, `
		INSERT INTO saga_claims (order_id, event_id, status, lease_expires_at, updated_at)
		VALUES ($1, $2, 'running', CURRENT_TIMESTAMP + INTERVAL '2 minutes', CURRENT_TIMESTAMP)
		ON CONFLICT (order_id) DO UPDATE
		SET event_id = EXCLUDED.event_id,
		    status = 'running',
		    lease_expires_at = EXCLUDED.lease_expires_at,
		    updated_at = EXCLUDED.updated_at
		WHERE saga_claims.status NOT IN ('completed', 'compensated')
		  AND (saga_claims.event_id = EXCLUDED.event_id
		       OR saga_claims.lease_expires_at < CURRENT_TIMESTAMP)
		RETURNING order_id
	`, orderID, eventID).Scan(&claimedOrderID)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return claimedOrderID == orderID, nil
}

// Observe persists the latest saga snapshot and renews the worker's lease in
// one transaction. Two workers can run the same saga after a Kafka rebalance;
// once either finishes it, late updates from the other are dropped so a
// finished saga never looks unfinished.
func (r *Repository) Observe(ctx context.Context, current *saga.Saga) error {
	if len(current.StepLogs) == 0 {
		return nil
	}
	payload, err := json.Marshal(current)
	if err != nil {
		return err
	}
	step := current.StepLogs[len(current.StepLogs)-1]

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var claimed saga.SagaStatus
	err = tx.QueryRow(ctx, `SELECT status FROM saga_claims WHERE order_id = $1 FOR UPDATE`, current.ID).Scan(&claimed)
	if err != nil && err != pgx.ErrNoRows {
		return err
	}
	if claimed.Terminal() {
		return nil
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO saga_logs (id, saga_id, step_name, status, payload, error_message, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (saga_id, step_name, status) DO UPDATE
		SET payload = EXCLUDED.payload,
		    error_message = EXCLUDED.error_message,
		    created_at = EXCLUDED.created_at
	`, uuid.New().String(), current.ID, step.StepName, step.Status, payload, step.Error, time.Now()); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE saga_claims
		SET status = $2,
		    lease_expires_at = CURRENT_TIMESTAMP + INTERVAL '2 minutes',
		    updated_at = CURRENT_TIMESTAMP
		WHERE order_id = $1
	`, current.ID, current.Status); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// GetPersistedSaga returns the latest durable saga snapshot for an order.
func (r *Repository) GetPersistedSaga(ctx context.Context, sagaID string) (*saga.Saga, bool, error) {
	var payload []byte
	err := r.db.QueryRow(ctx, `
		SELECT payload
		FROM saga_logs
		WHERE saga_id = $1
		ORDER BY created_at DESC
		LIMIT 1
	`, sagaID).Scan(&payload)
	if err == pgx.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	current := &saga.Saga{}
	if err := json.Unmarshal(payload, current); err != nil {
		return nil, false, err
	}
	return current, true, nil
}

// GetByID retrieves an order with its items, or nil if it does not exist.
func (r *Repository) GetByID(ctx context.Context, id string) (*Order, error) {
	order, err := scanOrder(r.db.QueryRow(ctx, `SELECT `+orderColumns+` FROM orders WHERE id = $1`, id))
	if err != nil || order == nil {
		return nil, err
	}
	order.Items, err = getOrderItems(ctx, r.db, id)
	if err != nil {
		return nil, err
	}
	return order, nil
}

type querier interface {
	Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error)
}

func getOrderItems(ctx context.Context, db querier, orderID string) ([]OrderItem, error) {
	rows, err := db.Query(ctx, `
		SELECT id, order_id, sku, name, quantity, unit_price_cents, total_cents
		FROM order_items WHERE order_id = $1
	`, orderID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[OrderItem])
}

// Transition moves an order to a new status only if it is still in one of the
// from states. It reports false when another writer got there first.
func (r *Repository) Transition(ctx context.Context, id string, from []OrderStatus, to OrderStatus) (bool, error) {
	allowed := make([]string, len(from))
	for i, status := range from {
		allowed[i] = string(status)
	}
	result, err := r.db.Exec(ctx, `
		UPDATE orders SET status = $2, updated_at = $3 WHERE id = $1 AND status = ANY($4)
	`, id, to, time.Now(), allowed)
	if err != nil {
		return false, err
	}
	return result.RowsAffected() == 1, nil
}

// RequeueStalledSagas republishes the original event for checkouts nobody is
// working on: the worker stopped renewing its lease, or the event was
// dead-lettered before any worker could claim it. The second case waits longer
// so that ordinary consumer lag does not trigger it.
func (r *Repository) RequeueStalledSagas(ctx context.Context) (int64, error) {
	result, err := r.db.Exec(ctx, `
		UPDATE outbox_events
		SET published_at = NULL, claimed_at = NULL
		WHERE event_type = $1
		  AND (
			(published_at < CURRENT_TIMESTAMP - INTERVAL '2 minutes' AND aggregate_id IN (
				SELECT order_id FROM saga_claims
				WHERE status NOT IN ('completed', 'compensated')
				  AND lease_expires_at < CURRENT_TIMESTAMP
			))
			OR
			(published_at < CURRENT_TIMESTAMP - INTERVAL '10 minutes' AND aggregate_id IN (
				SELECT id FROM orders
				WHERE status = 'pending'
				  AND NOT EXISTS (SELECT 1 FROM saga_claims WHERE order_id = orders.id)
			))
		  )
	`, events.OrderCreated)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected(), nil
}

// List retrieves orders with filtering and pagination
func (r *Repository) List(ctx context.Context, filter *OrderFilter) ([]*Order, int64, error) {
	// Count total
	var total int64
	countQuery := `SELECT COUNT(*) FROM orders WHERE 1=1`
	args := []interface{}{}
	argIndex := 1

	if filter.UserID != "" {
		countQuery += fmt.Sprintf(" AND user_id = $%d", argIndex)
		args = append(args, filter.UserID)
		argIndex++
	}
	if filter.Status != "" {
		countQuery += fmt.Sprintf(" AND status = $%d", argIndex)
		args = append(args, filter.Status)
		argIndex++
	}

	if err := r.db.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	// Query orders
	query := `SELECT id, user_id, status, total_cents, currency, created_at, updated_at
			  FROM orders WHERE 1=1`

	args = []interface{}{}
	argIndex = 1

	if filter.UserID != "" {
		query += fmt.Sprintf(" AND user_id = $%d", argIndex)
		args = append(args, filter.UserID)
		argIndex++
	}
	if filter.Status != "" {
		query += fmt.Sprintf(" AND status = $%d", argIndex)
		args = append(args, filter.Status)
		argIndex++
	}

	query += " ORDER BY created_at DESC"

	offset := (filter.Page - 1) * filter.PageSize
	query += fmt.Sprintf(" LIMIT $%d OFFSET $%d", argIndex, argIndex+1)
	args = append(args, filter.PageSize, offset)

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var orders []*Order
	for rows.Next() {
		order := &Order{}
		if err := rows.Scan(&order.ID, &order.UserID, &order.Status, &order.TotalCents, &order.Currency, &order.CreatedAt, &order.UpdatedAt); err != nil {
			return nil, 0, err
		}
		orders = append(orders, order)
	}

	return orders, total, nil
}

// GetByUserID retrieves orders for a specific user
func (r *Repository) GetByUserID(ctx context.Context, userID string, page, pageSize int) ([]*Order, int64, error) {
	return r.List(ctx, &OrderFilter{
		UserID:   userID,
		Page:     page,
		PageSize: pageSize,
	})
}

var _ Store = (*Repository)(nil)
