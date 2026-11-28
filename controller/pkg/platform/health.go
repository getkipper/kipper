package platform

import (
	"context"
	"errors"
	"net"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// ComponentReadFailure formats a non-nil error from a component health check.
// It returns "not found" for a missing object and "could not be read" with a
// reason for other failures, using a common message for API timeouts, network
// timeouts and context deadlines. A nil error panics.
func ComponentReadFailure(err error) string {
	var netErr net.Error
	switch {
	case apierrors.IsNotFound(err):
		return "not found"
	case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &netErr) && netErr.Timeout():
		return "could not be read: the API server did not answer in time"
	default:
		return "could not be read: " + err.Error()
	}
}
