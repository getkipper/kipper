package deliver

import (
	"context"
	"errors"
	"time"
)

// DefaultPauses sets the delays between successive delivery attempts.
var DefaultPauses = []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second}

// MaxRetryAfter limits the delay a receiver can request before [Retry] gives
// up.
const MaxRetryAfter = 2 * time.Minute

type finalError struct{ error }

func (e finalError) Unwrap() error { return e.error }

type throttledError struct {
	error
	after time.Duration
}

func (e throttledError) Unwrap() error { return e.error }

// Final marks err as permanent or unsafe to retry because the message may have
// arrived.
func Final(err error) error { return finalError{err} }

// Throttled marks err with the minimum delay requested by the receiver. A zero
// delay leaves the retry schedule unchanged.
func Throttled(err error, after time.Duration) error { return throttledError{err, after} }

// ThrottledFor returns the delay and true for a [Throttled] error, even when
// wrapped. Other errors return zero and false.
func ThrottledFor(err error) (time.Duration, bool) {
	var throttled throttledError
	ok := errors.As(err, &throttled)
	return throttled.after, ok
}

// IsFinal reports whether err is or wraps an error marked by [Final].
func IsFinal(err error) bool {
	var final finalError
	return errors.As(err, &final)
}

// Retry calls send synchronously with at most one retry per pause. Each attempt
// uses [Bounded] with a fresh budget independent of parent cancellation. A
// nonpositive budget selects [DefaultBudget]. A panic is logged with label and
// counts as a [Final] failure.
//
// Retry waits for the longer of the next pause and the requested delay. It
// returns nil on success or the last error after a final failure, a delay
// request exceeding [MaxRetryAfter], or the last attempt.
func Retry(parent context.Context, budget time.Duration, label string, pauses []time.Duration, send func(context.Context) error) error {
	for attempt := 0; ; attempt++ {
		err := Final(errors.New("the send panicked"))
		Bounded(parent, budget, label, func(ctx context.Context) { err = send(ctx) })
		if err == nil || IsFinal(err) || attempt == len(pauses) {
			return err
		}
		pause := pauses[attempt]
		wait, _ := ThrottledFor(err)
		if wait > MaxRetryAfter {
			return err
		}
		time.Sleep(max(pause, wait))
	}
}
