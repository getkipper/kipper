package installer

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/getkipper/kipper/controller/pkg/platform"
)

// MemoryStallPercent is the minimum PSI full avg300 percentage that triggers
// a kip status warning. It measures time when all non-idle tasks wait on memory
// simultaneously, averaged over five minutes.
const MemoryStallPercent = 1.0

// memoryStateCheck is the command kip status runs on each node, part of the
// batch of host checks on workers.
var memoryStateCheck = memoryStateCommand("/proc/meminfo", "/proc/pressure/memory")

// memoryStateCommand builds a shell command that prints MemTotal and
// MemAvailable in KiB, followed by PSI data when the pressure file is readable.
// File paths are shell-quoted, and a missing pressure file is tolerated.
func memoryStateCommand(meminfo, pressure string) string {
	return fmt.Sprintf(`awk '$1=="MemTotal:"||$1=="MemAvailable:"{print $1, $2}' %s; cat %s 2>/dev/null || true`,
		shellQuote(meminfo), shellQuote(pressure))
}

// MemoryState holds a host's kernel-reported memory totals in bytes.
// StalledPercent is PSI full avg300, the five-minute average percentage of time
// when all non-idle tasks wait on memory simultaneously. Pressure indicates
// whether that value was read successfully.
type MemoryState struct {
	TotalBytes     int64
	AvailableBytes int64
	StalledPercent float64
	Pressure       bool
}

// Low reports whether available memory is below platform.LowMemoryPercent of
// the total. It returns false when the total is zero or negative.
func (m MemoryState) Low() bool {
	return platform.MemoryLow(m.AvailableBytes, m.TotalBytes)
}

// Stalling reports whether the five-minute average percentage of time spent
// with all non-idle tasks waiting on memory reaches MemoryStallPercent.
// It returns false when pressure data is unavailable.
func (m MemoryState) Stalling() bool {
	return m.Pressure && m.StalledPercent >= MemoryStallPercent
}

// AvailablePercent returns the available share of total memory as a whole
// percentage, rounded down and clamped to 0 through 100. It returns zero when
// the total is zero or negative.
func (m MemoryState) AvailablePercent() int {
	return platform.MemoryAvailablePercent(m.AvailableBytes, m.TotalBytes)
}

// ReadMemoryState reads the host's total and available memory and, where the
// kernel provides it, the five-minute average memory pressure. It runs a host
// command through client and returns an error if the command fails or either
// memory total is missing or invalid. Missing or invalid pressure data leaves
// Pressure false.
func ReadMemoryState(client CommandRunner) (MemoryState, error) {
	out, err := client.Run(memoryStateCheck)
	if err != nil {
		return MemoryState{}, fmt.Errorf("reading the memory state: %w", err)
	}
	return parseMemoryState(out)
}

func parseMemoryState(out string) (MemoryState, error) {
	var state MemoryState
	var haveTotal, haveAvailable bool
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "MemTotal:", "MemAvailable:":
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return MemoryState{}, fmt.Errorf("reading the memory state: unexpected %s value %q", fields[0], fields[1])
			}
			if fields[0] == "MemTotal:" {
				state.TotalBytes, haveTotal = kb*1024, true
			} else {
				state.AvailableBytes, haveAvailable = kb*1024, true
			}
		case "full":
			for _, f := range fields[1:] {
				if v, ok := strings.CutPrefix(f, "avg300="); ok {
					if pct, err := strconv.ParseFloat(v, 64); err == nil {
						state.StalledPercent, state.Pressure = pct, true
					}
				}
			}
		}
	}
	if !haveTotal || !haveAvailable {
		return MemoryState{}, fmt.Errorf("reading the memory state: MemTotal or MemAvailable missing from /proc/meminfo")
	}
	return state, nil
}
