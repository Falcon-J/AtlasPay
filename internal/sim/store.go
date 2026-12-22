package sim

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/atlaspay/platform/internal/common/saga"
	"github.com/atlaspay/platform/internal/inventory"
	"github.com/atlaspay/platform/internal/order"
	"github.com/atlaspay/platform/internal/payment"
	"github.com/atlaspay/platform/pkg/events"
)

// The stores below model the PostgreSQL repositories. Each method is one
// atomic step, as its SQL statement or transaction is. conformance_test.go
// runs the same assertions against these and the real repositories.

type claim struct {
	eventID string
	status  saga.SagaStatus
	lease   time.Time
}

type outboxRow struct {
	order.OutboxEvent
	orderID              string
	claimedAt, published time.Time
}

type orderStore struct {
	hook   func(ctx context.Context, what string) error
	now    func() time.Time
	orders []*order.Order
	claims map[string]*claim
	sagas  map[string][]byte
	outbox []*outboxRow
}

func newOrderStore(now func() time.Time, hook func(context.Context, string) error) *orderStore {
	return &orderStore{hook: hook, now: now, claims: map[string]*claim{}, sagas: map[string][]byte{}}
}

func (s *orderStore) find(id string) *order.Order {
	for _, o := range s.orders {
		if o.ID == id {
			return o
		}
	}
	return nil
}

func clone(o *order.Order) *order.Order {
	copied := *o
	copied.Items = append([]order.OrderItem(nil), o.Items...)
	return &copied
}

func (s *orderStore) Create(ctx context.Context, o *order.Order, event *events.Event) (*order.Order, error) {
	if err := s.hook(ctx, "insert order and outbox event"); err != nil {
		return nil, err
	}
	if o.IdempotencyKey != "" {
		for _, existing := range s.orders {
			if existing.UserID == o.UserID && existing.IdempotencyKey == o.IdempotencyKey {
				return clone(existing), nil
			}
		}
	}
	o.Status = order.StatusPending
	s.orders = append(s.orders, clone(o))
	if event != nil {
		payload, err := json.Marshal(event)
		if err != nil {
			return nil, err
		}
		s.outbox = append(s.outbox, &outboxRow{
			OutboxEvent: order.OutboxEvent{ID: event.ID, Topic: events.TopicOrders, Payload: payload}, orderID: o.ID,
		})
	}
	return o, nil
}

func (s *orderStore) GetByID(ctx context.Context, id string) (*order.Order, error) {
	if err := s.hook(ctx, "read order"); err != nil {
		return nil, err
	}
	if o := s.find(id); o != nil {
		return clone(o), nil
	}
	return nil, nil
}

func (s *orderStore) GetByUserID(context.Context, string, int, int) ([]*order.Order, int64, error) {
	return nil, 0, errors.New("not modelled")
}

func (s *orderStore) Transition(ctx context.Context, id string, from []order.OrderStatus, to order.OrderStatus) (bool, error) {
	if err := s.hook(ctx, "update order status"); err != nil {
		return false, err
	}
	o := s.find(id)
	if o == nil {
		return false, nil
	}
	for _, status := range from {
		if o.Status == status {
			o.Status = to
			return true, nil
		}
	}
	return false, nil
}

func (s *orderStore) ClaimSaga(ctx context.Context, orderID, eventID string) (bool, error) {
	if err := s.hook(ctx, "claim saga"); err != nil {
		return false, err
	}
	c := s.claims[orderID]
	if c != nil && c.status.Terminal() {
		return false, nil
	}
	if c != nil && c.eventID != eventID && !c.lease.Before(s.now()) {
		return false, nil
	}
	s.claims[orderID] = &claim{eventID: eventID, status: saga.SagaRunning, lease: s.now().Add(2 * time.Minute)}
	return true, nil
}

func (s *orderStore) Observe(ctx context.Context, current *saga.Saga) error {
	if err := s.hook(ctx, "save saga progress"); err != nil {
		return err
	}
	c := s.claims[current.ID]
	if c != nil && c.status.Terminal() {
		return nil
	}
	payload, err := json.Marshal(current)
	if err != nil {
		return err
	}
	s.sagas[current.ID] = payload
	if c != nil {
		c.status, c.lease = current.Status, s.now().Add(2*time.Minute)
	}
	return nil
}

func (s *orderStore) GetPersistedSaga(ctx context.Context, id string) (*saga.Saga, bool, error) {
	if err := s.hook(ctx, "read saga progress"); err != nil {
		return nil, false, err
	}
	payload, ok := s.sagas[id]
	if !ok {
		return nil, false, nil
	}
	current := &saga.Saga{}
	return current, true, json.Unmarshal(payload, current)
}

func (s *orderStore) RequeueStalledSagas(ctx context.Context) (int64, error) {
	if err := s.hook(ctx, "requeue stalled sagas"); err != nil {
		return 0, err
	}
	var requeued int64
	for _, row := range s.outbox {
		if row.published.IsZero() {
			continue
		}
		var stalled bool
		if c := s.claims[row.orderID]; c != nil {
			stalled = !c.status.Terminal() && c.lease.Before(s.now()) && row.published.Before(s.now().Add(-2*time.Minute))
		} else {
			stalled = s.find(row.orderID).Status == order.StatusPending && row.published.Before(s.now().Add(-10*time.Minute))
		}
		if stalled {
			row.published, row.claimedAt = time.Time{}, time.Time{}
			requeued++
		}
	}
	return requeued, nil
}

func (s *orderStore) pending(row *outboxRow) bool {
	return row.published.IsZero() && (row.claimedAt.IsZero() || row.claimedAt.Before(s.now().Add(-time.Minute)))
}

func (s *orderStore) ClaimPendingOutbox(ctx context.Context, limit int) ([]order.OutboxEvent, error) {
	if err := s.hook(ctx, "claim outbox events"); err != nil {
		return nil, err
	}
	var claimed []order.OutboxEvent
	for _, row := range s.outbox {
		if len(claimed) < limit && s.pending(row) {
			row.claimedAt = s.now()
			claimed = append(claimed, row.OutboxEvent)
		}
	}
	return claimed, nil
}

func (s *orderStore) markOutbox(ctx context.Context, id string, published time.Time) error {
	if err := s.hook(ctx, "update outbox event"); err != nil {
		return err
	}
	for _, row := range s.outbox {
		if row.ID == id {
			row.claimedAt, row.published = time.Time{}, published
		}
	}
	return nil
}

func (s *orderStore) MarkOutboxPublished(ctx context.Context, id string) error {
	return s.markOutbox(ctx, id, s.now())
}

func (s *orderStore) MarkOutboxFailed(ctx context.Context, id string, _ error) error {
	return s.markOutbox(ctx, id, time.Time{})
}

type inventoryStore struct {
	hook         func(ctx context.Context, what string) error
	items        map[string]*inventory.InventoryItem
	reservations []*inventory.Reservation

	// Removing a safeguard replaces an atomic operation with the
	// read-then-write version that is easy to write by accident.
	noRowLock    bool
	noSettleOnce bool
}

func newInventoryStore(hook func(context.Context, string) error) *inventoryStore {
	return &inventoryStore{hook: hook, items: map[string]*inventory.InventoryItem{}}
}

func (s *inventoryStore) GetBySKU(_ context.Context, sku string) (*inventory.InventoryItem, error) {
	item := s.items[sku]
	if item == nil {
		return nil, nil
	}
	copied := *item
	return &copied, nil
}

func (s *inventoryStore) forOrder(orderID, sku string) *inventory.Reservation {
	for _, r := range s.reservations {
		if r.OrderID == orderID && r.SKU == sku {
			return r
		}
	}
	return nil
}

func (s *inventoryStore) ReserveStock(ctx context.Context, orderID string, items []inventory.ReserveItemRequest) ([]*inventory.Reservation, error) {
	if err := s.hook(ctx, "reserve stock"); err != nil {
		return nil, err
	}
	var held, created []*inventory.Reservation
	for _, want := range inventory.MergeLines(items) {
		item := s.items[want.SKU]
		if item == nil {
			return nil, inventory.StockErrorf("item %s not found", want.SKU)
		}
		if existing := s.forOrder(orderID, want.SKU); existing != nil {
			if existing.Status == inventory.ReservationReleased {
				return nil, inventory.StockErrorf("reservation for %s was already released", want.SKU)
			}
			held = append(held, existing)
			continue
		}
		if item.AvailableQuantity() < want.Quantity {
			return nil, inventory.StockErrorf("insufficient stock for %s: available=%d, requested=%d", want.SKU, item.AvailableQuantity(), want.Quantity)
		}
		created = append(created, &inventory.Reservation{
			OrderID: orderID, SKU: want.SKU, Quantity: want.Quantity, Status: inventory.ReservationReserved,
		})
	}
	if s.noRowLock {
		if err := s.hook(ctx, "write reservation"); err != nil {
			return nil, err
		}
	}
	for _, r := range created {
		s.items[r.SKU].ReservedQty += r.Quantity
	}
	s.reservations = append(s.reservations, created...)
	return append(held, created...), nil
}

func (s *inventoryStore) settle(ctx context.Context, orderID, status string, soldFactor int) error {
	if err := s.hook(ctx, "settle reservation"); err != nil {
		return err
	}
	var moving []*inventory.Reservation
	for _, r := range s.reservations {
		if r.OrderID == orderID && r.Status == inventory.ReservationReserved {
			moving = append(moving, r)
		}
	}
	if s.noSettleOnce && len(moving) > 0 {
		if err := s.hook(ctx, "write stock"); err != nil {
			return err
		}
	}
	for _, r := range moving {
		r.Status = status
		s.items[r.SKU].ReservedQty -= r.Quantity
		s.items[r.SKU].Quantity -= r.Quantity * soldFactor
	}
	return nil
}

func (s *inventoryStore) ReleaseStock(ctx context.Context, orderID string) error {
	return s.settle(ctx, orderID, inventory.ReservationReleased, 0)
}

func (s *inventoryStore) CommitStock(ctx context.Context, orderID string) error {
	return s.settle(ctx, orderID, inventory.ReservationCommitted, 1)
}

func (s *inventoryStore) GetReservationsByOrder(_ context.Context, orderID string) ([]*inventory.Reservation, error) {
	var found []*inventory.Reservation
	for _, r := range s.reservations {
		if r.OrderID == orderID {
			copied := *r
			found = append(found, &copied)
		}
	}
	return found, nil
}

func (s *inventoryStore) UpdateStock(_ context.Context, sku string, quantity int) error {
	if s.items[sku] == nil {
		return inventory.StockErrorf("item %s not found", sku)
	}
	s.items[sku].Quantity += quantity
	return nil
}

type paymentStore struct {
	hook     func(ctx context.Context, what string) error
	payments []*payment.Payment
	newID    func() string
}

func (s *paymentStore) CreateIfAbsent(ctx context.Context, p *payment.Payment) (bool, error) {
	if err := s.hook(ctx, "insert payment"); err != nil {
		return false, err
	}
	for _, existing := range s.payments {
		if existing.IdempotencyKey == p.IdempotencyKey {
			return false, nil
		}
	}
	p.ID, p.Status = s.newID(), payment.PaymentProcessing
	copied := *p
	s.payments = append(s.payments, &copied)
	return true, nil
}

func (s *paymentStore) get(ctx context.Context, match func(*payment.Payment) bool) (*payment.Payment, error) {
	if err := s.hook(ctx, "read payment"); err != nil {
		return nil, err
	}
	for _, p := range s.payments {
		if match(p) {
			copied := *p
			return &copied, nil
		}
	}
	return nil, nil
}

func (s *paymentStore) GetByID(ctx context.Context, id string) (*payment.Payment, error) {
	return s.get(ctx, func(p *payment.Payment) bool { return p.ID == id })
}

func (s *paymentStore) GetByIdempotencyKey(ctx context.Context, key string) (*payment.Payment, error) {
	return s.get(ctx, func(p *payment.Payment) bool { return p.IdempotencyKey == key })
}

func (s *paymentStore) Transition(ctx context.Context, id string, from, to payment.PaymentStatus, reason string) (bool, error) {
	if err := s.hook(ctx, "update payment status"); err != nil {
		return false, err
	}
	for _, p := range s.payments {
		if p.ID == id && p.Status == from {
			p.Status, p.FailureReason = to, reason
			return true, nil
		}
	}
	return false, nil
}

var (
	_ order.Store     = (*orderStore)(nil)
	_ inventory.Store = (*inventoryStore)(nil)
	_ payment.Store   = (*paymentStore)(nil)
)
