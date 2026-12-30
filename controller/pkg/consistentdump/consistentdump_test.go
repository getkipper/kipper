package consistentdump

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOnlyPostgresAndMySQLHaveConsistentDumps(t *testing.T) {
	assert.True(t, Supported("postgres"))
	assert.True(t, Supported("mysql"))
	for _, other := range []string{"mongodb", "redis", "rabbitmq", "minio", "opensearch", "mailhog", ""} {
		assert.False(t, Supported(other), other)
	}
}
