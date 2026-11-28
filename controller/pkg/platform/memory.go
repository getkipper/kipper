package platform

// LowMemoryPercent is the share of a node's memory below which kip status and
// the console warn that memory is low. It matches the node-exporter mixin's
// NodeMemoryHighUtilization alert, which fires when MemAvailable is under 10%
// of MemTotal. kip status reads MemAvailable. The console only has capacity
// minus the kubelet's working set, which can read higher.
const LowMemoryPercent = 10

// MemoryLow reports whether available bytes are below LowMemoryPercent of
// total. A zero or negative total means the size is unknown and returns false.
func MemoryLow(available, total int64) bool {
	if total <= 0 {
		return false
	}
	return available*100 < total*LowMemoryPercent
}

// MemoryAvailablePercent returns available as a whole percentage of total,
// rounded down and clamped to 0 through 100. Both inputs are in bytes.
// A zero or negative total returns 0.
func MemoryAvailablePercent(available, total int64) int {
	if total <= 0 {
		return 0
	}
	available = max(0, min(available, total))
	return int(available * 100 / total)
}
