package payment

import (
	"context"
	"math/rand"
	"strings"
	"time"

	"github.com/atlaspay/platform/internal/common/errors"
	"github.com/atlaspay/platform/internal/common/logger"
	"github.com/atlaspay/platform/internal/common/metrics"
)

// Store is the persistence the payment service needs. *Repository is the
// PostgreSQL implementation; tests use an in-memory fake.
type Store interface {
	CreateIfAbsent(ctx context.Context, payment *Payment) (bool, error)
	GetByID(ctx context.Context, id string) (*Payment, error)
	GetByIdempotencyKey(ctx context.Context, key string) (*Payment, error)
	Transition(ctx context.Context, id string, from, to PaymentStatus, failureReason string) (bool, error)
}

// Gateway charges a payment with an external processor. Implementations must
// be idempotent on Payment.IdempotencyKey (as Stripe, Adyen and others are),
// because a payment left in "processing" by a crash is charged again on replay.
type Gateway interface {
	Charge(ctx context.Context, payment *Payment) (approved bool, declineReason string, err error)
}

// Service handles payment business logic
type Service struct {
	repo    Store
	gateway Gateway
}

// NewService creates a payment service backed by the simulated gateway.
func NewService(repo Store) *Service {
	return NewServiceWithGateway(repo, SimulatedGateway{Latency: 100 * time.Millisecond})
}

// NewServiceWithGateway creates a payment service with an explicit gateway.
func NewServiceWithGateway(repo Store, gateway Gateway) *Service {
	return &Service{repo: repo, gateway: gateway}
}

// ProcessPaymentV2 processes a payment with idempotency (for HTTP handlers)
func (s *Service) ProcessPaymentV2(ctx context.Context, userID string, req *CreatePaymentRequest) (*Payment, error) {
	return s.processPaymentInternal(ctx, userID, req)
}

// processPaymentInternal is safe to call any number of times with the same
// idempotency key. The unique key is the concurrency boundary; the returned
// error always reflects the payment's real outcome, including on replay:
//
//   - completed  -> payment, nil
//   - failed     -> payment, ErrPaymentFailed
//   - processing -> a previous attempt crashed or is in flight; resume it
//   - refunded   -> ErrConflict (a refunded payment must not confirm an order)
func (s *Service) processPaymentInternal(ctx context.Context, userID string, req *CreatePaymentRequest) (*Payment, error) {
	payment := &Payment{
		OrderID:        req.OrderID,
		UserID:         userID,
		AmountCents:    req.AmountCents,
		Currency:       req.Currency,
		PaymentMethod:  req.PaymentMethod,
		IdempotencyKey: req.IdempotencyKey,
	}

	created, err := s.repo.CreateIfAbsent(ctx, payment)
	if err != nil {
		return nil, errors.ErrInternalServer.WithDetails(err.Error())
	}
	if !created {
		existing, err := s.repo.GetByIdempotencyKey(ctx, req.IdempotencyKey)
		if err != nil {
			return nil, errors.ErrInternalServer.WithDetails(err.Error())
		}
		if existing == nil {
			return nil, errors.ErrInternalServer.WithDetails("idempotent payment disappeared after conflict")
		}
		if existing.OrderID != req.OrderID || existing.UserID != userID ||
			existing.AmountCents != req.AmountCents || existing.Currency != req.Currency ||
			existing.PaymentMethod != req.PaymentMethod {
			return nil, errors.ErrConflict.WithDetails("idempotency key is already used for another payment")
		}

		logger.Info(ctx).
			Str("payment_id", existing.ID).
			Str("idempotency_key", req.IdempotencyKey).
			Str("status", string(existing.Status)).
			Msg("idempotent payment replay")

		if existing.Status != PaymentProcessing && existing.Status != PaymentPending {
			return outcome(existing)
		}
		payment = existing
	}

	return s.finalize(ctx, payment)
}

// finalize charges a processing payment and records the result with a
// compare-and-set, so two concurrent replays cannot record different outcomes.
func (s *Service) finalize(ctx context.Context, payment *Payment) (*Payment, error) {
	startTime := time.Now()
	approved, declineReason, err := s.gateway.Charge(ctx, payment)
	duration := time.Since(startTime)
	if err != nil {
		// Outcome unknown: leave the payment in processing so a replay resumes it.
		return nil, errors.ErrServiceUnavailable.WithDetails("payment gateway unavailable: " + err.Error())
	}

	to, reason := PaymentCompleted, ""
	if !approved {
		to, reason = PaymentFailed, declineReason
	}
	won, err := s.repo.Transition(ctx, payment.ID, payment.Status, to, reason)
	if err != nil {
		return nil, errors.ErrInternalServer.WithDetails(err.Error())
	}
	if !won {
		// Another replay finalized it first; report what it recorded.
		current, err := s.repo.GetByID(ctx, payment.ID)
		if err != nil {
			return nil, errors.ErrInternalServer.WithDetails(err.Error())
		}
		if current == nil {
			return nil, errors.ErrInternalServer.WithDetails("payment disappeared during finalize")
		}
		return outcome(current)
	}

	payment.Status = to
	payment.FailureReason = reason
	if approved {
		logger.Info(ctx).
			Str("payment_id", payment.ID).
			Str("order_id", payment.OrderID).
			Int64("amount_cents", payment.AmountCents).
			Msg("payment completed successfully")
		metrics.RecordPayment("success", payment.PaymentMethod, duration)
	} else {
		logger.Warn(ctx).
			Str("payment_id", payment.ID).
			Str("order_id", payment.OrderID).
			Str("reason", reason).
			Msg("payment failed")
		metrics.RecordPayment("failed", payment.PaymentMethod, duration)
	}
	return outcome(payment)
}

func outcome(p *Payment) (*Payment, error) {
	switch p.Status {
	case PaymentCompleted:
		return p, nil
	case PaymentFailed:
		return p, errors.ErrPaymentFailed.WithDetails(p.FailureReason)
	case PaymentRefunded:
		return p, errors.ErrConflict.WithDetails("payment was already refunded")
	default:
		return p, errors.ErrServiceUnavailable.WithDetails("payment outcome not yet known")
	}
}

// ProcessPayment satisfies the saga.PaymentService interface
func (s *Service) ProcessPayment(ctx context.Context, orderID, userID string, amountCents int64, currency, method, idempotencyKey string) error {
	_, err := s.processPaymentInternal(ctx, userID, &CreatePaymentRequest{
		OrderID:        orderID,
		AmountCents:    amountCents,
		Currency:       currency,
		PaymentMethod:  method,
		IdempotencyKey: idempotencyKey,
	})
	return err
}

// GetPayment retrieves a payment by ID
func (s *Service) GetPayment(ctx context.Context, id string) (*Payment, error) {
	payment, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, errors.ErrInternalServer.WithDetails(err.Error())
	}
	if payment == nil {
		return nil, errors.ErrNotFound.WithDetails("payment not found")
	}
	return payment, nil
}

// RefundPayment refunds a completed payment exactly once. The status check
// and the write are one conditional UPDATE, so concurrent refunds race safely:
// one wins and the rest get a conflict.
func (s *Service) RefundPayment(ctx context.Context, id string, reason string) (*Payment, error) {
	payment, err := s.GetPayment(ctx, id)
	if err != nil {
		return nil, err
	}
	if payment.Status != PaymentCompleted {
		return nil, errors.ErrBadRequest.WithDetails("can only refund completed payments")
	}

	won, err := s.repo.Transition(ctx, id, PaymentCompleted, PaymentRefunded, reason)
	if err != nil {
		return nil, errors.ErrInternalServer.WithDetails(err.Error())
	}
	if !won {
		return nil, errors.ErrConflict.WithDetails("payment was refunded or changed concurrently")
	}

	payment.Status = PaymentRefunded
	payment.FailureReason = reason
	logger.Info(ctx).
		Str("payment_id", id).
		Str("reason", reason).
		Msg("payment refunded")
	return payment, nil
}

// SimulatedGateway stands in for a card processor. It is deterministic for
// keys the demos and tests rely on: "FAIL" declines, "SAGA-"/"DEMO-" approve.
type SimulatedGateway struct {
	Latency time.Duration
}

// Charge implements Gateway.
func (g SimulatedGateway) Charge(ctx context.Context, payment *Payment) (bool, string, error) {
	select {
	case <-ctx.Done():
		return false, "", ctx.Err()
	case <-time.After(g.Latency):
	}

	key := payment.IdempotencyKey
	switch {
	case strings.HasPrefix(key, "FAIL"):
		return false, "Payment declined by processor", nil
	case strings.HasPrefix(key, "SAGA-"), strings.HasPrefix(key, "DEMO-"):
		return true, "", nil
	}
	if rand.Float32() < 0.95 {
		return true, "", nil
	}
	return false, "Payment declined by processor", nil
}
