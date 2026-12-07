package saga

import (
	"context"
	"errors"
	"net/http"

	apperrors "github.com/atlaspay/platform/internal/common/errors"
)

// ErrSuspended means a step kept failing with a transient error after the
// in-process retry budget. The saga is left running (not compensated) so the
// event can be redelivered and resumed: a timed-out payment call has an
// unknown outcome, and releasing inventory before that outcome is known could
// ship goods that were never paid for, or cancel goods that were.
var ErrSuspended = errors.New("saga suspended after transient step failures")

// IsTransient reports whether a step error is an infrastructure failure
// (dependency down, timeout, 5xx) rather than a business decision such as a
// declined payment or insufficient stock. Only business failures compensate.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var appErr *apperrors.AppError
	if errors.As(err, &appErr) {
		return appErr.Code >= http.StatusInternalServerError
	}
	return false
}
