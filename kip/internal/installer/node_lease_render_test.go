package installer

import (
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getkipper/kipper/kip/internal/ssh"
)

// leaseHost responds to lease acquisition with answer and records Run and
// RunStdin commands so tests can check whether they ran inside the lease.
type leaseHost struct {
	answer   string
	commands []string
	released atomic.Bool
}

// releaseOnClose marks the lease released when kip closes the held session's stdin.
type releaseOnClose struct {
	*io.PipeWriter
	released *atomic.Bool
}

func (r releaseOnClose) Close() error {
	r.released.Store(true)
	return r.PipeWriter.Close()
}

func (h *leaseHost) Run(command string) (string, error) {
	h.commands = append(h.commands, command)
	return "", nil
}
func (h *leaseHost) RunStdin(command string, _ io.Reader) (string, error) { return h.Run(command) }
func (h *leaseHost) Start(string) (*ssh.Held, error) {
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	go func() {
		_, _ = io.WriteString(stdoutW, h.answer+"\n")
		_, _ = io.Copy(io.Discard, stdinR)
		_ = stdoutW.Close()
	}()
	return &ssh.Held{Stdin: releaseOnClose{stdinW, &h.released}, Stdout: stdoutR, Wait: func() error { return nil }}, nil
}
func (*leaseHost) SurvivesSSHRateLimit() bool             { return true }
func (*leaseHost) ConfirmFreshConnection() error          { return nil }
func (*leaseHost) ObservedAddress(string) (string, error) { return "", nil }

const grantedLease = leaseAcquired + " 7 0123456789abcdef0123456789abcdef"

func TestInstallSetsUpLonghornInsideTheNodeLease(t *testing.T) {
	h := &leaseHost{answer: grantedLease}
	// The empty host has no os-release, which stops the setup at its first read.
	_ = setUpLonghornStorage(h, false, false)
	require.NotEmpty(t, h.commands)
	assert.Contains(t, h.commands[0], "kipper-node-lifecycle.owner", "the first command runs inside the lease")
}

func TestInstallSetsUpNoLonghornWhileAnotherRunHoldsTheLease(t *testing.T) {
	h := &leaseHost{answer: leaseHeld + " kip node add 203.0.113.7"}
	err := setUpLonghornStorage(h, false, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "running on this cluster (kip node add 203.0.113.7)")
	assert.Contains(t, err.Error(), "Longhorn storage was not changed")
	assert.Empty(t, h.commands)
}

func TestWithNodeLeaseRefusesAConnectionThatCannotHoldIt(t *testing.T) {
	ran := false
	err := WithNodeLease(&drainHost{}, "kip upgrade", "Longhorn", func(CommandRunner) error { ran = true; return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kip cannot take the node lifecycle lease over this connection, so Longhorn was not changed")
	assert.False(t, ran)
}

func TestWithNodeLeaseReleasesTheLeaseAfterRun(t *testing.T) {
	h := &leaseHost{answer: grantedLease}
	require.NoError(t, WithNodeLease(h, "kip upgrade", "Longhorn", func(c CommandRunner) error {
		_, err := c.Run("true")
		return err
	}))
	require.NotEmpty(t, h.commands)
	assert.Contains(t, h.commands[0], "kipper-node-lifecycle.owner", "the command ran inside the lease")
	assert.True(t, h.released.Load(), "the lease is released")
}

func TestWithNodeLeaseReleasesTheLeaseWhenRunFails(t *testing.T) {
	h := &leaseHost{answer: grantedLease}
	err := WithNodeLease(h, "kip upgrade", "Longhorn", func(CommandRunner) error {
		return errors.New("chart apply failed")
	})
	require.EqualError(t, err, "chart apply failed")
	assert.True(t, h.released.Load(), "the lease is released after a failed run")
}
