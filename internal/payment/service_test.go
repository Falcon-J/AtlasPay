package payment

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apperrors "github.com/atlaspay/platform/internal/common/errors"
)

// memStore mimics the PostgreSQL semantics the service relies on: a unique
// idempotency key and compare-and-set status transitions.
type memStore struct {
	mu    sync.Mutex
	byID  map[string]*Payment
	byKey map[string]string
	seq   int
}

func newMemStore() *memStore {
	return &memStore{byID: map[string]*Payment{}, byKey: map[string]string{}}
}

func (m *memStore) CreateIfAbsent(_ context.Context, p *Payment) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.byKey[p.IdempotencyKey]; exists {
		return false, nil
	}
	m.seq++
	p.ID = fmt.Sprintf("pay-%d", m.seq)
	p.Status = PaymentProcessing
	stored := *p
	m.byID[p.ID] = &stored
	m.byKey[p.IdempotencyKey] = p.ID
	return true, nil
}

func (m *memStore) GetByID(_ context.Context, id string) (*Payment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.byID[id]
	if !ok {
		return nil, nil
	}
	cp := *p
	return &cp, nil
}

func (m *memStore) GetByIdempotencyKey(ctx context.Context, key string) (*Payment, error) {
	m.mu.Lock()
	id, ok := m.byKey[key]
	m.mu.Unlock()
	if !ok {
		return nil, nil
	}
	return m.GetByID(ctx, id)
}

func (m *memStore) Transition(_ context.Context, id string, from, to PaymentStatus, reason string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.byID[id]
	if !ok || p.Status != from {
		return false, nil
	}
	p.Status = to
	p.FailureReason = reason
	return true, nil
}

func (m *memStore) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.byID)
}

type fakeGateway struct {
	calls   atomic.Int32
	approve bool
	err     error
	delay   time.Duration
}

func (g *fakeGateway) Charge(context.Context, *Payment) (bool, string, error) {
	g.calls.Add(1)
	time.Sleep(g.delay)
	if g.err != nil {
		return false, "", g.err
	}
	if !g.approve {
		return false, "declined", nil
	}
	return true, "", nil
}

func request(key string) *CreatePaymentRequest {
	return &CreatePaymentRequest{OrderID: "order-1", AmountCents: 1999, Currency: "USD", PaymentMethod: "card", IdempotencyKey: key}
}

func statusCode(err error) int {
	var appErr *apperrors.AppError
	if stderrors.As(err, &appErr) {
		return appErr.Code
	}
	return 0
}

func TestReplayOfDeclinedPaymentStillFails(t *testing.T) {
	// Regression: a replay used to return the stored payment with a nil error,
	// so a redelivered saga would confirm an order whose payment was declined.
	store := newMemStore()
	svc := NewServiceWithGateway(store, &fakeGateway{approve: false})

	for attempt := 1; attempt <= 2; attempt++ {
		p, err := svc.ProcessPaymentV2(t.Context(), "user-1", request("key-1"))
		if statusCode(err) != http.StatusPaymentRequired {
			t.Fatalf("attempt %d: err=%v, want 402 payment failed", attempt, err)
		}
		if p == nil || p.Status != PaymentFailed {
			t.Fatalf("attempt %d: payment=%#v, want failed", attempt, p)
		}
	}
	if store.count() != 1 {
		t.Fatalf("payments stored = %d, want 1", store.count())
	}
}

func TestReplayOfCompletedPaymentDoesNotChargeTwice(t *testing.T) {
	store := newMemStore()
	gateway := &fakeGateway{approve: true}
	svc := NewServiceWithGateway(store, gateway)

	first, err := svc.ProcessPaymentV2(t.Context(), "user-1", request("key-1"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.ProcessPaymentV2(t.Context(), "user-1", request("key-1"))
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || second.Status != PaymentCompleted {
		t.Fatalf("replay returned %#v, want same completed payment %s", second, first.ID)
	}
	if gateway.calls.Load() != 1 {
		t.Fatalf("gateway charged %d times, want 1", gateway.calls.Load())
	}
}

func TestGatewayOutageLeavesPaymentResumable(t *testing.T) {
	store := newMemStore()
	gateway := &fakeGateway{err: stderrors.New("connection reset")}
	svc := NewServiceWithGateway(store, gateway)

	_, err := svc.ProcessPaymentV2(t.Context(), "user-1", request("key-1"))
	if statusCode(err) != http.StatusServiceUnavailable {
		t.Fatalf("err=%v, want 503 so the saga retries instead of compensating", err)
	}
	stuck, _ := store.GetByIdempotencyKey(t.Context(), "key-1")
	if stuck.Status != PaymentProcessing {
		t.Fatalf("status=%s, want processing (outcome unknown)", stuck.Status)
	}

	gateway.err = nil
	gateway.approve = true
	p, err := svc.ProcessPaymentV2(t.Context(), "user-1", request("key-1"))
	if err != nil || p.Status != PaymentCompleted || p.ID != stuck.ID {
		t.Fatalf("resume: payment=%#v err=%v, want the same payment completed", p, err)
	}
}

func TestIdempotencyKeyReuseWithDifferentAmountConflicts(t *testing.T) {
	svc := NewServiceWithGateway(newMemStore(), &fakeGateway{approve: true})
	if _, err := svc.ProcessPaymentV2(t.Context(), "user-1", request("key-1")); err != nil {
		t.Fatal(err)
	}
	other := request("key-1")
	other.AmountCents = 1
	if _, err := svc.ProcessPaymentV2(t.Context(), "user-1", other); statusCode(err) != http.StatusConflict {
		t.Fatalf("err=%v, want 409", err)
	}
}

func TestConcurrentDuplicateRequestsCreateOnePayment(t *testing.T) {
	store := newMemStore()
	svc := NewServiceWithGateway(store, &fakeGateway{approve: true, delay: 5 * time.Millisecond})

	const workers = 64
	var wg sync.WaitGroup
	ids := make([]string, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p, err := svc.ProcessPaymentV2(context.Background(), "user-1", request("key-1"))
			errs[i] = err
			if p != nil {
				ids[i] = p.ID
			}
		}(i)
	}
	wg.Wait()

	if store.count() != 1 {
		t.Fatalf("payments stored = %d, want exactly 1", store.count())
	}
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("worker %d got id=%q err=%v; every caller must see the same completed payment", i, ids[i], errs[i])
		}
	}
	final, _ := store.GetByID(t.Context(), ids[0])
	if final.Status != PaymentCompleted {
		t.Fatalf("final status=%s, want completed", final.Status)
	}
}

func TestConcurrentRefundsSucceedOnce(t *testing.T) {
	store := newMemStore()
	svc := NewServiceWithGateway(store, &fakeGateway{approve: true})
	p, err := svc.ProcessPaymentV2(t.Context(), "user-1", request("key-1"))
	if err != nil {
		t.Fatal(err)
	}

	const workers = 32
	var wg sync.WaitGroup
	var wins atomic.Int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.RefundPayment(context.Background(), p.ID, "customer request"); err == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("successful refunds = %d, want exactly 1", wins.Load())
	}
}
