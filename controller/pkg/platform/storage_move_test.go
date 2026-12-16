package platform

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStorageMoveMarkNamesItsCommand(t *testing.T) {
	local, encrypting := StorageMoveMark("kipper-storage-move-u", false), StorageMoveMark("kipper-storage-move-u", true)
	assert.Equal(t, "kipper-storage-move-u", local)
	assert.NotEqual(t, local, encrypting)
	assert.Equal(t, "kip service storage longhorn db", StorageMoveCommand(local, "db"))
	assert.Equal(t, "Longhorn", StorageMoveDestination(local))
	assert.Equal(t, "kip service storage encrypt db", StorageMoveCommand(encrypting, "db"))
	assert.Equal(t, "an encrypted volume", StorageMoveDestination(encrypting))
}
