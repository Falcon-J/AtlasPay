package saga

import (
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

// IsBusinessFailure reports whether a dependency understood the request and
// said no: a declined card, not enough stock, a conflicting state. Only these
// answers may trigger compensation.
//
// The list is explicit so the default is the safe direction. An error nobody
// classified (a raw database error, a cancelled context, a 401 caused by a
// rotated service token) is an unknown outcome, not a refusal.
func IsBusinessFailure(err error) bool {
	var appErr *apperrors.AppError
	if !errors.As(err, &appErr) {
		return false
	}
	switch appErr.Code {
	case http.StatusBadRequest, http.StatusPaymentRequired, http.StatusConflict, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// IsTransient reports whether a step error leaves the outcome unknown.
func IsTransient(err error) bool {
	return err != nil && !IsBusinessFailure(err)
}
