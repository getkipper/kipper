//go:build !windows

package installer

import (
	"os"
	"syscall"
)

// openWithoutBlocking opens path for reading without waiting for a writer
// when it is a pipe, so the caller can refuse it.
func openWithoutBlocking(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // the operator chose this path
}
