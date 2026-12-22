package order

import (
	"context"

	"github.com/atlaspay/platform/internal/common/saga"
	"github.com/atlaspay/platform/pkg/events"
)

// OutboxEvent is a committed event waiting to reach Kafka.
type OutboxEvent struct {
	ID      string
	Topic   string
	Payload []byte
}

// Store is the persistence the order service needs. *Repository is the
// PostgreSQL implementation; internal/sim has an in-memory one, and its
// conformance test holds both to the same behavior.
type Store interface {
	saga.Observer
	// Create returns the stored order, or the original order when the user's
	// idempotency key was already used.
	Create(ctx context.Context, order *Order, event *events.Event) (*Order, error)
	GetByID(ctx context.Context, id string) (*Order, error)
	GetByUserID(ctx context.Context, userID string, page, pageSize int) ([]*Order, int64, error)
	Transition(ctx context.Context, id string, from []OrderStatus, to OrderStatus) (bool, error)

	ClaimSaga(ctx context.Context, orderID, eventID string) (bool, error)
	GetPersistedSaga(ctx context.Context, sagaID string) (*saga.Saga, bool, error)
	RequeueStalledSagas(ctx context.Context) (int64, error)

	ClaimPendingOutbox(ctx context.Context, limit int) ([]OutboxEvent, error)
	MarkOutboxPublished(ctx context.Context, id string) error
	MarkOutboxFailed(ctx context.Context, id string, publishErr error) error
}

// Publisher sends an event to the broker.
type Publisher interface {
	Publish(ctx context.Context, topic string, event *events.Event) error
}
