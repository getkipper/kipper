package deliver_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getkipper/kipper/console-api/internal/deliver"
)

var errRefused = errors.New("connection refused")

func attempts(t *testing.T, pauses []time.Duration, outcomes ...error) (made int, starts []time.Time, err error) {
	t.Helper()
	err = deliver.Retry(context.Background(), time.Second, "test", pauses, func(ctx context.Context) error {
		_, bounded := ctx.Deadline()
		assert.True(t, bounded, "each attempt has a time limit")
		starts = append(starts, time.Now())
		made++
		return outcomes[min(made, len(outcomes))-1]
	})
	return made, starts, err
}

func TestRetryStopsAfterASuccess(t *testing.T) {
	made, _, err := attempts(t, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}, errRefused, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, made)
}

func TestRetryGivesUpAfterTheLastPause(t *testing.T) {
	made, _, err := attempts(t, []time.Duration{time.Millisecond, time.Millisecond}, errRefused)
	assert.ErrorIs(t, err, errRefused)
	assert.Equal(t, 3, made)

	made, _, err = attempts(t, nil, errRefused)
	assert.ErrorIs(t, err, errRefused)
	assert.Equal(t, 1, made)
}

func TestRetryDoesNotRepeatAFinalFailure(t *testing.T) {
	made, _, err := attempts(t, []time.Duration{time.Millisecond}, deliver.Final(errRefused))
	assert.ErrorIs(t, err, errRefused)
	assert.Equal(t, 1, made)
}

func TestRetryWaitsAsLongAsTheReceiverAsks(t *testing.T) {
	made, starts, err := attempts(t, []time.Duration{time.Millisecond}, deliver.Throttled(errRefused, 80*time.Millisecond), nil)
	require.NoError(t, err)
	require.Equal(t, 2, made)
	assert.GreaterOrEqual(t, starts[1].Sub(starts[0]), 80*time.Millisecond)

	made, _, err = attempts(t, []time.Duration{time.Millisecond}, deliver.Throttled(errRefused, time.Hour))
	wait, _ := deliver.ThrottledFor(err)
	assert.Equal(t, time.Hour, wait)
	assert.Equal(t, 1, made, "an hour is longer than an alert can wait, and asking sooner is what the receiver refused")
}

func TestRetryTreatsAPanicAsAFinalFailure(t *testing.T) {
	made := 0
	err := deliver.Retry(context.Background(), time.Second, "test", []time.Duration{time.Millisecond}, func(context.Context) error {
		made++
		panic("boom")
	})
	assert.Error(t, err)
	assert.Equal(t, 1, made)
}
