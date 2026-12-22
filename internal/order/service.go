package order

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/atlaspay/platform/internal/common/errors"
	"github.com/atlaspay/platform/internal/common/logger"
	"github.com/atlaspay/platform/internal/common/metrics"
	"github.com/atlaspay/platform/internal/common/saga"
	"github.com/atlaspay/platform/internal/inventory"
	"github.com/atlaspay/platform/pkg/events"
	"github.com/google/uuid"
)

// InventoryPort is what checkout needs from inventory: saga stock operations
// plus catalog lookups for server-side pricing.
type InventoryPort interface {
	saga.InventoryService
	GetItem(ctx context.Context, sku string) (*inventory.InventoryItem, error)
}

// Service handles order business logic
type Service struct {
	repo         Store
	inventorySvc InventoryPort
	paymentSvc   saga.PaymentService
	orchestrator *saga.Orchestrator
	producer     Publisher
	kafkaEnabled bool
}

// NewServiceWithKafka creates a new order service with optional Kafka order processing.
func NewServiceWithKafka(repo Store, inventorySvc InventoryPort, paymentSvc saga.PaymentService, producer Publisher, kafkaEnabled bool) *Service {
	return &Service{
		repo:         repo,
		inventorySvc: inventorySvc,
		paymentSvc:   paymentSvc,
		orchestrator: saga.NewOrchestrator(repo),
		producer:     producer,
		kafkaEnabled: kafkaEnabled,
	}
}

// SetRetryBudget bounds how long one saga step is retried in-process before
// the saga is suspended for redelivery. Zero suspends on the first failure.
func (s *Service) SetRetryBudget(budget time.Duration) {
	s.orchestrator.TransientRetryBudget = budget
}

// CreateOrder creates a new order
func (s *Service) CreateOrder(ctx context.Context, userID string, req *CreateOrderRequest) (*Order, error) {
	for _, item := range req.Items {
		if item.Quantity < 1 || item.Quantity > MaxLineQuantity {
			return nil, errors.ErrBadRequest.WithDetails(fmt.Sprintf("quantity must be between 1 and %d", MaxLineQuantity))
		}
	}
	lines := req.merged()
	order := &Order{
		ID:             uuid.New().String(),
		UserID:         userID,
		Currency:       "USD",
		Items:          make([]OrderItem, len(lines)),
		IdempotencyKey: req.IdempotencyKey,
	}
	if req.IdempotencyKey != "" {
		order.RequestHash = hashLines(lines)
	}

	// Price every line from the inventory catalog. Client-supplied prices are
	// never trusted; the total charged is derived from server-side data only.
	for i, item := range lines {
		catalogItem, err := s.inventorySvc.GetItem(ctx, item.SKU)
		if err != nil {
			var appErr *errors.AppError
			if stderrors.As(err, &appErr) && appErr.Code == http.StatusNotFound {
				return nil, errors.ErrBadRequest.WithDetails("unknown sku: " + item.SKU)
			}
			logger.Error(ctx).Err(err).Str("sku", item.SKU).Msg("failed to price order item")
			return nil, errors.ErrServiceUnavailable.WithDetails("inventory pricing unavailable")
		}
		if catalogItem == nil {
			return nil, errors.ErrBadRequest.WithDetails("unknown sku: " + item.SKU)
		}
		order.Items[i] = OrderItem{
			SKU:            item.SKU,
			Name:           catalogItem.Name,
			Quantity:       item.Quantity,
			UnitPriceCents: catalogItem.UnitPriceCents,
		}
	}

	order.CalculateTotal()

	var orderEvent *events.Event
	if s.kafkaEnabled {
		var err error
		orderEvent, err = s.newOrderCreatedEvent(order)
		if err != nil {
			return nil, errors.ErrInternalServer.WithDetails("failed to build order event")
		}
	}

	stored, err := s.repo.Create(ctx, order, orderEvent)
	if err != nil {
		logger.Error(ctx).Err(err).Msg("failed to create order")
		return nil, errors.ErrInternalServer.WithDetails("failed to create order")
	}
	if stored.ID != order.ID { // The key was already used; this is a retry.
		if stored.RequestHash != order.RequestHash {
			return nil, errors.ErrConflict.WithDetails("idempotency key was already used for a different order")
		}
		logger.Info(ctx).Str("order_id", stored.ID).Msg("idempotent order replay")
		return stored, nil
	}

	logger.Info(ctx).
		Str("order_id", order.ID).
		Str("user_id", userID).
		Int64("total_cents", order.TotalCents).
		Bool("kafka_enabled", s.kafkaEnabled).
		Msg("order created")

	if s.kafkaEnabled {
		metrics.RecordOrder("created", float64(order.TotalCents)/100)
		return order, nil
	}

	// Trigger Saga in background
	go s.executeOrderSaga(context.Background(), order)

	metrics.RecordOrder("created", float64(order.TotalCents)/100)
	return order, nil
}

func (s *Service) newOrderCreatedEvent(order *Order) (*events.Event, error) {
	items := make([]events.OrderItem, len(order.Items))
	for i, item := range order.Items {
		items[i] = events.OrderItem{
			SKU:            item.SKU,
			Name:           item.Name,
			Quantity:       item.Quantity,
			UnitPriceCents: item.UnitPriceCents,
		}
	}

	return events.NewEvent(events.OrderCreated, order.ID, order.ID, events.OrderCreatedPayload{
		OrderID:    order.ID,
		UserID:     order.UserID,
		Items:      items,
		TotalCents: order.TotalCents,
		Currency:   order.Currency,
	})
}

// StartOutboxPublisher delivers committed order events to Kafka, retries
// failures, and requeues checkouts whose worker disappeared. The database
// remains the source of truth for publication state.
func (s *Service) StartOutboxPublisher(ctx context.Context) {
	if !s.kafkaEnabled || s.producer == nil {
		return
	}

	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		recovery := time.NewTicker(15 * time.Second)
		defer recovery.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.PublishOutbox(ctx)
			case <-recovery.C:
				s.RecoverStalled(ctx)
			}
		}
	}()
}

// RecoverStalled requeues checkouts that stopped before reaching a final state.
func (s *Service) RecoverStalled(ctx context.Context) {
	requeued, err := s.repo.RequeueStalledSagas(ctx)
	if err != nil {
		logger.Error(ctx).Err(err).Msg("failed to requeue stalled sagas")
		return
	}
	if requeued > 0 {
		logger.Warn(ctx).Int64("count", requeued).Msg("requeued stalled sagas")
	}
}

// PublishOutbox publishes one batch of committed events.
func (s *Service) PublishOutbox(ctx context.Context) {
	pending, err := s.repo.ClaimPendingOutbox(ctx, 50)
	if err != nil {
		logger.Error(ctx).Err(err).Msg("failed to claim outbox events")
		return
	}

	for _, pendingEvent := range pending {
		var event events.Event
		if err := json.Unmarshal(pendingEvent.Payload, &event); err != nil {
			logger.Error(ctx).Err(err).Str("event_id", pendingEvent.ID).Msg("invalid outbox event")
			_ = s.repo.MarkOutboxFailed(ctx, pendingEvent.ID, err)
			continue
		}

		if err := s.producer.Publish(ctx, pendingEvent.Topic, &event); err != nil {
			logger.Error(ctx).Err(err).Str("event_id", pendingEvent.ID).Msg("outbox publish failed")
			_ = s.repo.MarkOutboxFailed(ctx, pendingEvent.ID, err)
			continue
		}

		if err := s.repo.MarkOutboxPublished(ctx, pendingEvent.ID); err != nil {
			logger.Error(ctx).Err(err).Str("event_id", pendingEvent.ID).Msg("failed to mark outbox event published")
		}
	}
}

// Handle processes order events from Kafka.
func (s *Service) Handle(ctx context.Context, event *events.Event) error {
	switch event.Type {
	case events.OrderCreated:
		var payload events.OrderCreatedPayload
		if err := event.UnmarshalPayload(&payload); err != nil {
			return err
		}

		persistedSaga, found, err := s.repo.GetPersistedSaga(ctx, payload.OrderID)
		if err != nil {
			return err
		}
		if found && persistedSaga.Status.Terminal() {
			logger.Info(ctx).
				Str("order_id", payload.OrderID).
				Str("saga_status", string(persistedSaga.Status)).
				Msg("ignoring redelivered terminal order event")
			return nil
		}

		eventID := event.ID
		if eventID == "" {
			eventID = event.CorrelationID
		}
		claimed, err := s.repo.ClaimSaga(ctx, payload.OrderID, eventID)
		if err != nil {
			return err
		}
		if !claimed {
			logger.Info(ctx).
				Str("order_id", payload.OrderID).
				Str("event_id", eventID).
				Msg("ignoring duplicate in-flight order event")
			return nil
		}

		order, err := s.GetOrder(ctx, payload.OrderID)
		if err != nil {
			return err
		}
		return s.executeOrderSaga(ctx, order)
	default:
		logger.Info(ctx).Str("event_type", string(event.Type)).Msg("order service ignored event")
		return nil
	}
}

func (s *Service) executeOrderSaga(ctx context.Context, order *Order) error {
	orderSaga := saga.OrderPlacementSaga(s, s.inventorySvc, s.paymentSvc)
	orderSaga.ID = order.ID

	sagaData := saga.OrderPlacementData{
		OrderID:        order.ID,
		UserID:         order.UserID,
		AmountCents:    order.TotalCents,
		Currency:       order.Currency,
		PaymentMethod:  "demo_card",
		IdempotencyKey: "SAGA-" + order.ID,
		Items:          make([]saga.OrderItem, len(order.Items)),
	}

	for i, item := range order.Items {
		sagaData.Items[i] = saga.OrderItem{
			SKU:      item.SKU,
			Quantity: item.Quantity,
		}
		if strings.HasPrefix(item.SKU, "FAIL-") {
			sagaData.IdempotencyKey = "FAIL-" + order.ID
		}
	}

	if err := s.orchestrator.Execute(ctx, orderSaga, sagaData); err != nil {
		logger.Error(ctx).Err(err).Str("order_id", order.ID).Msg("saga execution failed")
		if stderrors.Is(err, saga.ErrCompensated) {
			return nil
		}
		// Anything else is unfinished, not failed: the card may be charged.
		// Redelivery resumes it. Only compensation may fail an order.
		return err
	}

	logger.Info(ctx).Str("order_id", order.ID).Msg("saga execution completed")
	return nil
}

// GetSagaState retrieves the current status of a saga for an order
func (s *Service) GetSagaState(ctx context.Context, orderID string) (*saga.Saga, error) {
	persisted, found, err := s.repo.GetPersistedSaga(ctx, orderID)
	if err != nil {
		return nil, errors.ErrInternalServer.WithDetails(err.Error())
	}
	if !found {
		return nil, errors.ErrOrderNotFound
	}
	return persisted, nil
}

// GetOrder retrieves an order by ID
func (s *Service) GetOrder(ctx context.Context, id string) (*Order, error) {
	order, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, errors.ErrInternalServer.WithDetails(err.Error())
	}
	if order == nil {
		return nil, errors.ErrOrderNotFound
	}
	return order, nil
}

// GetUserOrders retrieves orders for a user
func (s *Service) GetUserOrders(ctx context.Context, userID string, page, pageSize int) ([]*Order, int64, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}

	orders, total, err := s.repo.GetByUserID(ctx, userID, page, pageSize)
	if err != nil {
		return nil, 0, errors.ErrInternalServer.WithDetails(err.Error())
	}
	return orders, total, nil
}

// transition moves an order with a compare-and-set. If the order is already in
// the target state the call is a replay and succeeds. Otherwise it returns the
// status that blocked the move.
func (s *Service) transition(ctx context.Context, id string, from []OrderStatus, to OrderStatus) (blockedBy OrderStatus, err error) {
	won, err := s.repo.Transition(ctx, id, from, to)
	if err != nil {
		return "", errors.ErrInternalServer.WithDetails(err.Error())
	}
	if won {
		logger.Info(ctx).Str("order_id", id).Str("new_status", string(to)).Msg("order status updated")
		return "", nil
	}
	order, err := s.GetOrder(ctx, id)
	if err != nil {
		return "", err
	}
	if order.Status == to {
		return "", nil
	}
	return order.Status, nil
}

// BeginCheckout closes the cancellation window. Cancel and checkout race on
// the same row, so exactly one of them moves the order out of pending.
func (s *Service) BeginCheckout(ctx context.Context, id string) error {
	blockedBy, err := s.transition(ctx, id, []OrderStatus{StatusPending}, StatusProcessing)
	if err != nil {
		return err
	}
	if blockedBy == "" || blockedBy == StatusConfirmed {
		return nil // Confirmed means a previous attempt finished; replay to the end.
	}
	return errors.ErrConflict.WithDetails("order is " + string(blockedBy))
}

// ConfirmOrder completes checkout after payment and stock commit.
func (s *Service) ConfirmOrder(ctx context.Context, id string) error {
	blockedBy, err := s.transition(ctx, id, []OrderStatus{StatusProcessing}, StatusConfirmed)
	if err == nil && blockedBy != "" {
		err = errors.ErrInternalServer.WithDetails("cannot confirm order in status " + string(blockedBy))
	}
	return err
}

// FailOrder marks an order as failed during compensation.
func (s *Service) FailOrder(ctx context.Context, id string) error {
	blockedBy, err := s.transition(ctx, id, []OrderStatus{StatusPending, StatusProcessing}, StatusFailed)
	if err == nil && blockedBy != "" {
		err = errors.ErrInternalServer.WithDetails("cannot fail order in status " + string(blockedBy))
	}
	return err
}

// CancelOrder cancels an order that has not started checkout.
func (s *Service) CancelOrder(ctx context.Context, id string) error {
	blockedBy, err := s.transition(ctx, id, []OrderStatus{StatusPending}, StatusCancelled)
	if err == nil && blockedBy != "" {
		err = errors.ErrConflict.WithDetails("order is already " + string(blockedBy) + " and can no longer be cancelled")
	}
	return err
}
