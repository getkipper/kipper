package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestConsistentBackupsReachTheCRAndBack(t *testing.T) {
	r := convertService("db", "shop", SvcSpec{Type: "postgres", ConsistentBackups: true})
	spec := r.Object.Object["spec"].(map[string]interface{})
	assert.Equal(t, true, spec["consistentBackups"])

	r = convertService("db", "shop", SvcSpec{Type: "postgres"})
	assert.NotContains(t, r.Object.Object["spec"], "consistentBackups")
}

func TestConsistentBackupsOnAnotherTypeAreRefused(t *testing.T) {
	m := &Manifest{Project: "shop", Services: map[string]SvcSpec{"cache": {Type: "redis", ConsistentBackups: true}}}
	assert.Error(t, Validate(m))
}

func TestConsistentBackupsNeedAnEngineWithDumps(t *testing.T) {
	for serviceType, ok := range map[string]bool{"postgres": true, "mysql": true, "mongodb": false, "redis": false} {
		m := &Manifest{Project: "shop", Services: map[string]SvcSpec{"db": {Type: serviceType, ConsistentBackups: true}}}
		err := Validate(m)
		if ok {
			assert.NoError(t, err, serviceType)
			continue
		}
		assert.ErrorContains(t, err, "postgres and mysql", serviceType)
	}
}
