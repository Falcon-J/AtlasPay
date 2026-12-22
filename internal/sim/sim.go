package sim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	apperrors "github.com/atlaspay/platform/internal/common/errors"
	"github.com/atlaspay/platform/internal/common/saga"
	"github.com/atlaspay/platform/internal/inventory"
	"github.com/atlaspay/platform/internal/order"
	"github.com/atlaspay/platform/internal/payment"
	"github.com/atlaspay/platform/pkg/events"
)

const (
	maxFaults    = 4
	maxTicks     = 5000
	maxIdle      = 12
	maxAttempts  = 3 // matches the Kafka consumer
	sku          = "console"
	priceCents   = 49900
	initialStock = 3
)

var (
	errConnection = errors.New("database connection lost")
	errTimeout    = apperrors.ErrServiceUnavailable.WithDetails("timed out")
)

// Safeguard names one protection that a run can remove.
type Safeguard string

const (
	None           Safeguard = ""
	RequestKey     Safeguard = "request-key"
	RowLock        Safeguard = "row-lock"
	PaymentKey     Safeguard = "payment-key"
	UnknownOutcome Safeguard = "unknown-outcome"
	SettleOnce     Safeguard = "settle-once"
	Recovery       Safeguard = "recovery"
)

// Safeguards lists every removable protection.
var Safeguards = []Safeguard{RequestKey, RowLock, PaymentKey, UnknownOutcome, SettleOnce, Recovery}

// Options selects one repeatable run.
type Options struct {
	Seed    int64
	Without Safeguard
}

// Purchase is one customer's intent to buy and how it ended.
type Purchase struct {
	Customer string `json:"customer"`
	Quantity int    `json:"quantity"`
	Declines bool   `json:"declines"` // the card will be refused
	Status   string `json:"status"`
	Charges  int    `json:"charges"`
	Orders   int    `json:"orders"`
}

// Result is the outcome of one run.
type Result struct {
	Seed       int64      `json:"seed"`
	Violation  string     `json:"violation,omitempty"`
	Faults     int        `json:"faults"`
	Purchases  []Purchase `json:"purchases"`
	StockStart int        `json:"stockStart"`
	StockLeft  int        `json:"stockLeft"`
	Steps      []Step     `json:"steps"`
}

type purchase struct {
	Purchase
	userID   string
	cancels  bool
	finished bool
}

type message struct {
	event    *events.Event
	order    string
	inFlight []*proc
	acked    bool
}

type run struct {
	*world
	orders    *orderStore
	inventory *inventoryStore
	payments  *paymentStore
	orderSvc  *order.Service
	invSvc    *inventory.Service
	paySvc    *payment.Service

	purchases []*purchase
	queue     []*message
	publisher *proc
	workers   [2]*proc
	card      map[string]bool // processor's record: key -> approved
	charges   map[string]int  // order ID -> captured charges
	keySuffix int
	violation string
}

// Run executes one seeded schedule to completion or to its first violation.
func Run(opts Options) Result {
	w := newWorld(opts)
	r := &run{world: w, card: map[string]bool{}, charges: map[string]int{}}
	clock := func() time.Time { return w.now }
	r.orders = newOrderStore(clock, w.db)
	r.inventory = newInventoryStore(w.db)
	r.inventory.noRowLock = opts.Without == RowLock
	r.inventory.noSettleOnce = opts.Without == SettleOnce
	r.inventory.items[sku] = &inventory.InventoryItem{SKU: sku, Name: "Console", Quantity: initialStock, UnitPriceCents: priceCents}
	r.payments = &paymentStore{hook: w.db, newID: func() string { return fmt.Sprintf("pay-%d", len(r.payments.payments)+1) }}

	r.invSvc = inventory.NewService(r.inventory)
	r.paySvc = payment.NewServiceWithGateway(r.payments, cardNetwork{r})
	r.orderSvc = order.NewServiceWithKafka(r.orders, inventoryClient{r}, paymentClient{r}, broker{r}, true)
	r.orderSvc.SetRetryBudget(0) // Kafka-level retries cover the same path without wall-clock sleeps.

	for i, name := range []string{"Asha", "Ben"} {
		p := &purchase{userID: name}
		p.Customer = name
		p.Quantity = 1 + w.rng.Intn(2)
		p.Declines = w.rng.Float64() < 0.2
		p.cancels = i == 1 && w.rng.Float64() < 0.25
		r.purchases = append(r.purchases, p)
		w.spawn(laneClient, name, func(ctx context.Context) error { return r.shop(ctx, p) }).noCrash = true
	}

	r.loop()
	w.stop()
	return r.result()
}

// Search runs count seeds starting at from. It returns how many ran and the
// shortest violating run among them, if any.
func Search(without Safeguard, from int64, count int) (ran, failed int, shortest *Result) {
	for i := 0; i < count; i++ {
		result := Run(Options{Seed: from + int64(i), Without: without})
		ran++
		if result.Violation == "" {
			continue
		}
		failed++
		if shortest == nil || len(result.Steps) < len(shortest.Steps) {
			shortest = &result
		}
	}
	return ran, failed, shortest
}

func (r *run) loop() {
	idle := 0
	for tick := 0; tick < maxTicks && r.violation == ""; tick++ {
		ready := r.runnable()
		redeliverable := r.redeliverable()
		publishable := (r.publisher == nil || r.publisher.done) && r.outboxPending()

		choices := len(ready) + len(redeliverable)
		if publishable {
			choices++
		}
		if choices == 0 {
			if r.settled() {
				break
			}
			if idle++; idle > maxIdle {
				break
			}
			// Nothing can move until a lease expires. Skip ahead, then let the
			// recovery loop look for abandoned checkouts.
			r.now = r.now.Add(3 * time.Minute)
			if r.opts.Without != Recovery {
				r.record("note", workerLanes[0], workerLanes[0], "", "3 minutes later: look for stalled checkouts")
				r.spawn(workerLanes[0], "", func(ctx context.Context) error {
					r.orderSvc.RecoverStalled(ctx)
					return nil
				}).noCrash = true
			}
			continue
		}
		r.now = r.now.Add(time.Duration(2+r.rng.Intn(12)) * time.Millisecond)

		pick := r.rng.Intn(choices)
		switch {
		case pick < len(ready):
			p := ready[pick]
			if !p.noCrash && p.waiting == nil && r.fault(0.02) {
				r.crash(p)
			} else {
				r.run(p)
			}
		case pick < len(ready)+len(redeliverable):
			r.deliver(redeliverable[pick-len(ready)])
		default:
			r.publisher = r.spawn(laneAPI, "", func(ctx context.Context) error {
				r.orderSvc.PublishOutbox(ctx)
				return nil
			})
		}
		r.checkSafety()
	}
	if r.violation == "" {
		r.checkSettled()
	}
}

// shop is one customer: place an order, retry until the server answers, and
// sometimes change their mind.
func (r *run) shop(ctx context.Context, p *purchase) error {
	defer func() { p.finished = true }()
	var orderID string
	for attempt := 1; ; attempt++ {
		request := &order.CreateOrderRequest{Items: []order.CreateOrderItemRequest{{SKU: sku, Quantity: p.Quantity}}}
		if r.opts.Without != RequestKey {
			request.IdempotencyKey = "purchase-" + p.Customer
		}
		text := "orders " + units(p.Quantity)
		if attempt > 1 {
			text = "gets no answer, " + text + " again"
		}
		err := r.call(ctx, laneAPI, text, func(ctx context.Context) (string, error) {
			placed, err := r.orderSvc.CreateOrder(ctx, p.userID, request)
			if err != nil {
				return "", err
			}
			orderID = placed.ID
			return "201 order accepted", nil
		})
		if err == nil {
			break
		}
	}
	if !p.cancels {
		return nil
	}
	return r.call(ctx, laneAPI, "cancels the order", func(ctx context.Context) (string, error) {
		if err := r.orderSvc.CancelOrder(ctx, orderID); err != nil {
			return "", err
		}
		return "200 cancelled", nil
	})
}

func (r *run) outboxPending() bool {
	for _, row := range r.orders.outbox {
		if r.orders.pending(row) {
			return true
		}
	}
	return false
}

func (r *run) freeWorker() int {
	for i, p := range r.workers {
		if p == nil || p.done {
			return i
		}
	}
	return -1
}

// redeliverable lists messages Kafka could hand to a free worker: new ones,
// ones whose worker died, and (rarely) one whose worker is still alive, which
// is what a consumer-group rebalance does.
func (r *run) redeliverable() []*message {
	if r.freeWorker() < 0 {
		return nil
	}
	var ready []*message
	for _, m := range r.queue {
		if m.acked {
			continue
		}
		active := 0
		for _, p := range m.inFlight {
			if !p.done {
				active++
			}
		}
		if active == 0 || (active == 1 && r.fault(0.08)) {
			ready = append(ready, m)
		}
	}
	return ready
}

func (r *run) deliver(m *message) {
	slot := r.freeWorker()
	lane := workerLanes[slot]
	text := "receives order.created"
	if len(m.inFlight) > 0 {
		text = "receives order.created again"
	}
	r.record("note", lane, lane, m.order, text)
	p := r.spawn(lane, m.order, func(ctx context.Context) error {
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			if err := r.orderSvc.Handle(ctx, m.event); err == nil {
				m.acked = true
				return nil
			}
			if attempt < maxAttempts {
				r.record("note", lane, lane, m.order, "outcome unknown, will try again")
			}
		}
		r.record("note", lane, lane, m.order, "3 attempts failed, event moved to dead-letter queue")
		m.acked = true
		return nil
	})
	r.workers[slot] = p
	m.inFlight = append(m.inFlight, p)
}

func (r *run) settled() bool {
	for _, p := range r.purchases {
		if !p.finished {
			return false
		}
	}
	for _, o := range r.orders.orders {
		if !final(o.Status) {
			return false
		}
	}
	// The saga record must close too, or recovery would keep requeueing it.
	for _, c := range r.orders.claims {
		if !c.status.Terminal() {
			return false
		}
	}
	return !r.outboxUnpublished()
}

func (r *run) outboxUnpublished() bool {
	for _, row := range r.orders.outbox {
		if row.published.IsZero() {
			return true
		}
	}
	return false
}

func units(n int) string {
	if n == 1 {
		return "1 console"
	}
	return fmt.Sprintf("%d consoles", n)
}

func times(n int) string {
	if n == 2 {
		return "twice"
	}
	return fmt.Sprintf("%d times", n)
}

func final(s order.OrderStatus) bool {
	return s == order.StatusConfirmed || s == order.StatusFailed || s == order.StatusCancelled
}

func (r *run) fail(orderLabel, text string) {
	if r.violation == "" {
		r.violation = text
		r.record("violation", laneClient, laneClient, orderLabel, text)
	}
}

func (r *run) chargesFor(p *purchase) int {
	total := 0
	for _, o := range r.orders.orders {
		if o.UserID == p.userID {
			total += r.charges[o.ID]
		}
	}
	return total
}

// checkSafety runs after every step: things that must never be true, even for
// a moment.
func (r *run) checkSafety() {
	for _, p := range r.purchases {
		if n := r.chargesFor(p); n > 1 {
			r.fail(p.Customer, fmt.Sprintf("%s was charged %s for one purchase", p.Customer, times(n)))
		}
	}
	for _, o := range r.orders.orders {
		charged := r.charges[o.ID] > 0
		if charged && (o.Status == order.StatusFailed || o.Status == order.StatusCancelled) {
			r.fail(o.UserID, fmt.Sprintf("%s was charged for an order marked %s", o.UserID, o.Status))
		}
		if !charged && o.Status == order.StatusConfirmed {
			r.fail(o.UserID, fmt.Sprintf("%s got an order that was never paid for", o.UserID))
		}
	}
	item, sold := r.inventory.items[sku], 0
	for _, res := range r.inventory.reservations {
		if res.Status == inventory.ReservationCommitted {
			sold += res.Quantity
		}
	}
	if item.ReservedQty > item.Quantity {
		r.fail("", fmt.Sprintf("%s promised, only %d in stock", units(item.ReservedQty), item.Quantity))
	}
	if item.Quantity+sold != initialStock || item.ReservedQty < 0 {
		r.fail("", fmt.Sprintf("Stock is wrong: %d sold but %d deducted", sold, initialStock-item.Quantity))
	}
}

// checkSettled runs once nothing is left to do: things that must eventually be
// true.
func (r *run) checkSettled() {
	for _, o := range r.orders.orders {
		if !final(o.Status) {
			state := "stock still held"
			if r.charges[o.ID] > 0 {
				state = "card already charged"
			}
			r.fail(o.UserID, fmt.Sprintf("%s's order is stuck in %s, %s", o.UserID, o.Status, state))
			return
		}
	}
	if !r.settled() {
		r.fail("", "The system never settled")
	}
	if held := r.inventory.items[sku].ReservedQty; held != 0 {
		r.fail("", fmt.Sprintf("%d unit(s) still held after every order finished", held))
	}
}

func (r *run) result() Result {
	out := Result{Seed: r.opts.Seed, Violation: r.violation, Faults: r.used, StockStart: initialStock, StockLeft: r.inventory.items[sku].Quantity, Steps: r.steps}
	for _, p := range r.purchases {
		p.Charges = r.chargesFor(p)
		p.Status = "not placed"
		for _, o := range r.orders.orders {
			if o.UserID == p.userID {
				p.Orders++
				p.Status = string(o.Status)
			}
		}
		out.Purchases = append(out.Purchases, p.Purchase)
	}
	return out
}

func describe(err error) string {
	var app *apperrors.AppError
	if !errors.As(err, &app) {
		return err.Error()
	}
	text := app.Message
	if app.Code == 402 || app.Code == 409 || app.Code == 400 {
		text = app.Details
	}
	return fmt.Sprintf("%d %s", app.Code, strings.ToLower(text))
}

// The adapters below stand where the HTTP clients and Kafka stand in
// production.

type inventoryClient struct{ r *run }

func (c inventoryClient) GetItem(ctx context.Context, sku string) (*inventory.InventoryItem, error) {
	return c.r.invSvc.GetItem(ctx, sku)
}

func (c inventoryClient) ReserveStock(ctx context.Context, orderID string, items []saga.OrderItem) error {
	return c.r.call(ctx, laneInventory, "hold stock", func(ctx context.Context) (string, error) {
		return "200 stock held", c.r.invSvc.ReserveStock(ctx, orderID, items)
	})
}

func (c inventoryClient) ReleaseStock(ctx context.Context, orderID string) error {
	return c.r.call(ctx, laneInventory, "release the stock", func(ctx context.Context) (string, error) {
		return "200 stock released", c.r.invSvc.ReleaseStock(ctx, orderID)
	})
}

func (c inventoryClient) CommitStock(ctx context.Context, orderID string) error {
	return c.r.call(ctx, laneInventory, "deduct the stock", func(ctx context.Context) (string, error) {
		return "200 stock deducted", c.r.invSvc.CommitStock(ctx, orderID)
	})
}

type paymentClient struct{ r *run }

func (c paymentClient) ProcessPayment(ctx context.Context, orderID, userID string, amount int64, currency, method, key string) error {
	if c.r.opts.Without == PaymentKey {
		c.r.keySuffix++
		key = fmt.Sprintf("%s-%d", key, c.r.keySuffix)
	}
	err := c.r.call(ctx, lanePayment, "charge the card", func(ctx context.Context) (string, error) {
		return "200 paid", c.r.paySvc.ProcessPayment(ctx, orderID, userID, amount, currency, method, key)
	})
	if c.r.opts.Without == UnknownOutcome && saga.IsTransient(err) {
		return apperrors.ErrPaymentFailed.WithDetails("treated timeout as declined")
	}
	return err
}

// cardNetwork honors idempotency keys, as real processors do.
type cardNetwork struct{ r *run }

func (g cardNetwork) Charge(ctx context.Context, p *payment.Payment) (approved bool, reason string, err error) {
	err = g.r.call(ctx, laneCard, "capture $"+fmt.Sprint(p.AmountCents/100), func(ctx context.Context) (string, error) {
		g.r.park(current(ctx))
		known, seen := g.r.card[p.IdempotencyKey]
		if !seen {
			known = true
			for _, buyer := range g.r.purchases {
				if buyer.userID == p.UserID && buyer.Declines {
					known = false
				}
			}
			g.r.card[p.IdempotencyKey] = known
			if known {
				g.r.charges[p.OrderID]++
			}
		}
		approved = known
		switch {
		case !known:
			return "declined", nil
		case seen:
			return "approved (same key, not charged again)", nil
		}
		return "approved, money captured", nil
	})
	if err != nil {
		return false, "", err
	}
	return approved, "card declined", nil
}

type broker struct{ r *run }

func (b broker) Publish(ctx context.Context, _ string, event *events.Event) error {
	if err := b.r.db(ctx, "publish order.created"); err != nil {
		return err
	}
	copied := &events.Event{}
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(payload, copied); err != nil {
		return err
	}
	var created events.OrderCreatedPayload
	if err := copied.UnmarshalPayload(&created); err != nil {
		return err
	}
	b.r.queue = append(b.r.queue, &message{event: copied, order: created.UserID})
	b.r.record("note", laneAPI, laneAPI, created.UserID, "publishes order.created")
	return nil
}
