package platform

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

const mib = 1 << 20

func TestMemoryLow(t *testing.T) {
	for name, tc := range map[string]struct {
		available, total int64
		low              bool
	}{
		"small-node during the stall":  {340 * mib, 7752 * mib, true},
		"plenty available":             {2100 * mib, 7752 * mib, false},
		"exactly ten percent":          {100 * mib, 1000 * mib, false},
		"just under ten percent":       {100*mib - 1, 1000 * mib, true},
		"nothing available":            {0, 1000 * mib, true},
		"working set above capacity":   {-50 * mib, 1000 * mib, true},
		"unknown total":                {100 * mib, 0, false},
		"negative total from bad data": {100 * mib, -1, false},
	} {
		assert.Equal(t, tc.low, MemoryLow(tc.available, tc.total), name)
	}
}

func TestMemoryAvailablePercent(t *testing.T) {
	for name, tc := range map[string]struct {
		available, total int64
		percent          int
	}{
		"rounds down":                {340 * mib, 7752 * mib, 4},
		"whole":                      {500 * mib, 1000 * mib, 50},
		"all available":              {1000 * mib, 1000 * mib, 100},
		"more than total is clamped": {1200 * mib, 1000 * mib, 100},
		"negative is clamped":        {-1, 1000 * mib, 0},
		"unknown total":              {100 * mib, 0, 0},
	} {
		assert.Equal(t, tc.percent, MemoryAvailablePercent(tc.available, tc.total), name)
	}
}
