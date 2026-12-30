package handlers

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNewSQLDatabasesGetConsistentBackups(t *testing.T) {
	assert.True(t, newServiceConsistentBackups("postgres"))
	assert.True(t, newServiceConsistentBackups("mysql"))
	assert.False(t, newServiceConsistentBackups("mongodb"))
}
