//go:build !windows

package installer

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadVolumeKeyFileRefusesAPipeWithoutWaitingForAWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	done := make(chan error, 1)
	go func() {
		_, err := ReadVolumeKeyFile(path)
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a regular file")
	case <-time.After(5 * time.Second):
		t.Fatal("reading a pipe with no writer blocked")
	}
}

func TestImportVolumeKeyRefusesADisplacedPipeWithoutWaitingForAWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "displaced")
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	s := &volumeKeyServer{record: onRecord(), secret: keySecret(otherVolumeKey)}
	done := make(chan error, 1)
	go func() {
		_, _, err := ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600), path)
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--displaced")
		assert.Contains(t, err.Error(), "not a regular file")
		assert.Empty(t, s.applied)
	case <-time.After(5 * time.Second):
		t.Fatal("reading a pipe with no writer blocked")
	}
}
