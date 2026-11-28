package installer

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sharedMeminfo = `MemTotal:        7938048 kB
MemFree:          142336 kB
MemAvailable:     348160 kB
Buffers:            4112 kB
Cached:           572916 kB
`

const sharedPressure = `some avg10=11.70 avg60=10.41 avg300=12.72 total=986444089
full avg10=8.11 avg60=7.38 avg300=8.30 total=692016712
`

const idlePressure = `some avg10=0.00 avg60=0.00 avg300=0.00 total=1234
full avg10=0.00 avg60=0.00 avg300=0.00 total=567
`

// shellRunner runs commands in a local bash, so the tests exercise the real
// command against files in a temporary directory.
type shellRunner struct{}

func (shellRunner) Run(command string) (string, error) {
	out, err := exec.Command("bash", "-c", command).CombinedOutput()
	return string(out), err
}

func (shellRunner) RunStdin(command string, _ io.Reader) (string, error) {
	return shellRunner{}.Run(command)
}

func memoryHost(t *testing.T, meminfo, pressure string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "meminfo"), []byte(meminfo), 0o600))
	if pressure != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pressure"), []byte(pressure), 0o600))
	}
	return memoryStateCommand(filepath.Join(dir, "meminfo"), filepath.Join(dir, "pressure"))
}

func TestReadMemoryStateFromHostFiles(t *testing.T) {
	out, err := shellRunner{}.Run(memoryHost(t, sharedMeminfo, sharedPressure))
	require.NoError(t, err)
	state, err := parseMemoryState(out)
	require.NoError(t, err)

	assert.Equal(t, int64(7938048)*1024, state.TotalBytes)
	assert.Equal(t, int64(348160)*1024, state.AvailableBytes)
	assert.True(t, state.Pressure)
	assert.InDelta(t, 8.30, state.StalledPercent, 0.001)
	assert.True(t, state.Low())
	assert.True(t, state.Stalling())
}

func TestReadMemoryStateWithoutPressureFile(t *testing.T) {
	out, err := shellRunner{}.Run(memoryHost(t, sharedMeminfo, ""))
	require.NoError(t, err, "a kernel without PSI must not fail the command")
	state, err := parseMemoryState(out)
	require.NoError(t, err)

	assert.False(t, state.Pressure)
	assert.False(t, state.Stalling())
	assert.True(t, state.Low())
}

func TestMemoryStateHealthyHost(t *testing.T) {
	meminfo := "MemTotal:        7938048 kB\nMemAvailable:    2150400 kB\n"
	out, err := shellRunner{}.Run(memoryHost(t, meminfo, idlePressure))
	require.NoError(t, err)
	state, err := parseMemoryState(out)
	require.NoError(t, err)

	assert.False(t, state.Low())
	assert.False(t, state.Stalling())
}

func TestMemoryStateStallThreshold(t *testing.T) {
	for name, tc := range map[string]struct {
		avg300   float64
		stalling bool
	}{
		"below":   {0.99, false},
		"at":      {1.00, true},
		"above":   {8.30, true},
		"no time": {0, false},
	} {
		state := MemoryState{TotalBytes: 8 << 30, AvailableBytes: 4 << 30, Pressure: true, StalledPercent: tc.avg300}
		assert.Equal(t, tc.stalling, state.Stalling(), name)
	}
}

func TestParseMemoryStateRejectsIncompleteOutput(t *testing.T) {
	for name, out := range map[string]string{
		"empty":            "",
		"no MemAvailable":  "MemTotal: 7938048\n",
		"no MemTotal":      "MemAvailable: 348160\n",
		"garbage numbers":  "MemTotal: lots\nMemAvailable: some\n",
		"permission error": "awk: cannot open /proc/meminfo (Permission denied)\n",
	} {
		_, err := parseMemoryState(out)
		assert.Error(t, err, name)
	}
}

func TestReadMemoryStateWrapsRunnerErrors(t *testing.T) {
	_, err := ReadMemoryState(failingRunner{failOn: "meminfo"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading the memory state")
}
