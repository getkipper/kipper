package installer

import "os"

func openWithoutBlocking(path string) (*os.File, error) {
	return os.Open(path) //nolint:gosec // the operator chose this path
}
