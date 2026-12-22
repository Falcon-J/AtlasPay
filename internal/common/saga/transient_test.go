package saga

import (
	"context"
	"errors"
	"testing"
	"time"

	apperrors "github.com/atlaspay/platform/internal/common/errors"
)

type flakyPayment struct {
	failures int
	err      error
	calls    int
}

func (f *flakyPayment) ProcessPayment(context.Context, string, string, int64, string, string, string) error {
	f.calls++
	if f.calls <= f.failures {
		return f.err
	}
	return nil
}

func fastOrchestrator(budget time.Duration) *Orchestrator {
	o := NewOrchestrator()
	o.TransientRetryBudget = budget
	o.TransientRetryBaseDelay = time.Millisecond
	return o
}

func placementData() OrderPlacementData {
	return OrderPlacementData{OrderID: "order-1", UserID: "user-1", Items: []OrderItem{{SKU: "A", Quantity: 1}},
		AmountCents: 1999, Currency: "USD", PaymentMethod: "card", IdempotencyKey: "SAGA-order-1"}
}

func TestTransientPaymentFailureIsRetriedNotCompensated(t *testing.T) {
	inv, ord := &fakeInventoryService{}, &fakeOrderService{}
	pay := &flakyPayment{failures: 3, err: apperrors.ErrServiceUnavailable}

	err := fastOrchestrator(time.Second).Execute(context.Background(), OrderPlacementSaga(ord, inv, pay), placementData())
	if err != nil {
		t.Fatalf("expected retries to succeed, got %v", err)
	}
	if pay.calls != 4 || inv.released || !ord.confirmed {
		t.Fatalf("calls=%d released=%v confirmed=%v; want 4 calls, no release, confirmed", pay.calls, inv.released, ord.confirmed)
	}
}

func TestPersistentOutageSuspendsWithoutReleasingInventory(t *testing.T) {
	// A payment call that keeps timing out has an unknown outcome. Releasing
	// stock here could sell inventory the customer has already paid for.
	inv, ord := &fakeInventoryService{}, &fakeOrderService{}
	pay := &flakyPayment{failures: 1 << 30, err: apperrors.ErrServiceUnavailable}

	sg := OrderPlacementSaga(ord, inv, pay)
	err := fastOrchestrator(20*time.Millisecond).Execute(context.Background(), sg, placementData())
	if !errors.Is(err, ErrSuspended) {
		t.Fatalf("err=%v, want ErrSuspended", err)
	}
	if inv.released || ord.failed || sg.Status != SagaRunning {
		t.Fatalf("released=%v failed=%v status=%s; suspended saga must not compensate", inv.released, ord.failed, sg.Status)
	}
}

func TestDeclinedPaymentCompensatesImmediately(t *testing.T) {
	inv, ord := &fakeInventoryService{}, &fakeOrderService{}
	pay := &flakyPayment{failures: 1 << 30, err: apperrors.ErrPaymentFailed}

	err := fastOrchestrator(time.Second).Execute(context.Background(), OrderPlacementSaga(ord, inv, pay), placementData())
	if !errors.Is(err, ErrCompensated) {
		t.Fatalf("err=%v, want ErrCompensated", err)
	}
	if pay.calls != 1 || !inv.released {
		t.Fatalf("calls=%d released=%v; a business decline must not be retried and must release stock", pay.calls, inv.released)
	}
}

func TestOnlyExplicitBusinessAnswersCompensate(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"declined card", apperrors.ErrPaymentFailed, true},
		{"insufficient stock", apperrors.ErrInsufficientStock, true},
		{"conflict", apperrors.ErrConflict, true},
		{"dependency down", apperrors.ErrServiceUnavailable, false},
		{"rotated service token", apperrors.ErrUnauthorized, false},
		{"raw database error", errors.New("deadlock detected"), false},
		{"shutdown", context.Canceled, false},
	} {
		if got := IsBusinessFailure(tc.err); got != tc.want {
			t.Errorf("%s: business=%v, want %v", tc.name, got, tc.want)
		}
	}
}

type refusingCommit struct{ fakeInventoryService }

func (f *refusingCommit) CommitStock(context.Context, string) error { return apperrors.ErrConflict }

func TestNothingCompensatesAfterTheChargeSucceeds(t *testing.T) {
	inv, ord := &refusingCommit{}, &fakeOrderService{}
	err := fastOrchestrator(time.Millisecond).Execute(context.Background(), OrderPlacementSaga(ord, inv, &flakyPayment{}), placementData())
	if !errors.Is(err, ErrSuspended) {
		t.Fatalf("err=%v, want ErrSuspended", err)
	}
	if inv.released || ord.failed {
		t.Fatalf("released=%v failed=%v; a charged order must be finished, not failed", inv.released, ord.failed)
	}
}
