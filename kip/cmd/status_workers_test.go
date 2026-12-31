package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/getkipper/kipper/kip/internal/config"
	"github.com/getkipper/kipper/kip/internal/installer"
	"github.com/getkipper/kipper/kip/internal/k8s"
)

// statusHost answers the host check commands by what they read.
type statusHost struct {
	machineID string
	pending   string
	mounts    string
	failOpen  string
	kernel    string
	memory    string
}

func (h statusHost) Run(cmd string) (string, error) {
	switch {
	case cmd == "cat /etc/machine-id":
		return h.machineID + "\n", nil
	case cmd == "cat /etc/os-release":
		return "ID=debian\n", nil
	case strings.Contains(cmd, "uname -r"):
		if h.kernel == "" {
			return "running=7.0.0-38-generic\ninstalled=7.0.0-38-generic\ndenials=0\n", nil
		}
		return h.kernel, nil
	case strings.Contains(cmd, "/proc/meminfo"):
		if h.memory == "" {
			return memoryHealthy, nil
		}
		return h.memory, nil
	case strings.Contains(cmd, "needrestart -b"):
		return h.pending, nil
	case cmd == "cat /proc/mounts":
		return h.mounts, nil
	case strings.Contains(cmd, "ufw-failopen"):
		return h.failOpen, nil
	case strings.HasPrefix(cmd, "cat "+installer.ResolvConfPath()):
		return "nameserver 1.1.1.1\nnameserver 8.8.8.8\nnameserver 9.9.9.9\n", nil
	case strings.Contains(cmd, "/dev/tcp/"):
		return "1.1.1.1 ok\n8.8.8.8 ok\n9.9.9.9 ok\n", nil
	case strings.Contains(cmd, "kipper-access.service"):
		return "----kip-access----\n----kip-access----\nenabled \nactive \nnftables  \n", nil
	case strings.Contains(cmd, "longhorn"), strings.Contains(cmd, "kubectl"):
		return "", nil
	}
	return "", errors.New("unexpected command " + cmd)
}

func (h statusHost) RunStdin(cmd string, _ io.Reader) (string, error) { return h.Run(cmd) }

const (
	statusServerID  = "00000000000000000000000000000001"
	statusWorker1ID = "00000000000000000000000000000002"
	statusWorker2ID = "00000000000000000000000000000003"
)

func statusRecords() []installer.NodeRecord {
	return []installer.NodeRecord{
		{Name: "server-1", Host: "203.0.113.10", MachineID: statusServerID, Role: installer.NodeRoleServer, State: installer.NodeStateReady},
		{Name: "worker-1", Host: "203.0.113.11", MachineID: statusWorker1ID, Role: installer.NodeRoleWorker, State: installer.NodeStateReady},
		{Name: "worker-2", Host: "203.0.113.12", MachineID: statusWorker2ID, Role: installer.NodeRoleWorker, State: installer.NodeStateReady},
	}
}

const (
	memoryHealthy = "MemTotal: 7938048\nMemAvailable: 2202009\n" +
		"some avg10=0.00 avg60=0.00 avg300=0.00 total=12\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=5\n"
	memoryShort = "MemTotal: 7938048\nMemAvailable: 348160\n" +
		"some avg10=11.70 avg60=10.41 avg300=12.72 total=986444089\nfull avg10=8.11 avg60=7.38 avg300=8.30 total=692016712\n"
	memoryStallingOnly = "MemTotal: 7938048\nMemAvailable: 2202009\n" +
		"some avg10=3.00 avg60=2.50 avg300=2.10 total=99\nfull avg10=1.50 avg60=1.40 avg300=1.20 total=50\n"
	memoryLowNoPSI = "MemTotal: 7938048\nMemAvailable: 348160\n"
)

const csiMountRO = "/dev/longhorn/pvc-1 /var/lib/kubelet/pods/abc/volumes/kubernetes.io~csi/pvc-1/mount ext4 ro,relatime 0 0\n"

func TestHostChecksOnASingleNodeClusterAreUnlabelled(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, statusHost{machineID: statusServerID, pending: "NEEDRESTART-KSTA: 3\n"}, nil, nil)

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}}, server, nil)

	got := out.String()
	assert.Contains(t, got, "  DNS resolvers:\n    ✔  1.1.1.1, 8.8.8.8, 9.9.9.9\n\n")
	assert.Contains(t, got, "  Pending restarts:\n    ⚠  a kernel update is pending. Reboot with 'kip node reboot'\n\n")
	assert.Contains(t, got, "  Volume mounts:\n    ✔  no read-only volumes on 203.0.113.10\n\n")
	assert.NotContains(t, got, "server-1:")
}

func TestHostChecksOnAnUnreachableSingleServer(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, nil, errors.New("connection refused"), nil)

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}}, server, nil)

	assert.Equal(t, "  Memory:\n"+
		"    ⚠  not checked (could not reach the host over SSH: connection refused)\n\n"+
		"  DNS resolvers:\n"+
		"    ⚠  not checked (could not reach the host over SSH)\n\n"+
		"  Kernel:\n"+
		"    ⚠  not checked (could not reach the host over SSH)\n\n"+
		"  Pending restarts:\n"+
		"    ⚠  not checked (could not reach the host over SSH)\n\n"+
		"  Volume mounts:\n"+
		"    ⚠  not checked (could not reach the host over SSH)\n\n", out.String())
}

func TestHostChecksCoverEveryWorker(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10", BackupStorage: &config.BackupStorageRef{Mode: "external"}}
	records := statusRecords()
	server := serverTarget(cluster, statusHost{machineID: statusServerID}, nil, records)
	hosts := map[string]installer.CommandRunner{
		"203.0.113.11": statusHost{machineID: statusWorker1ID, pending: "NEEDRESTART-KSTA: 3\n", mounts: csiMountRO},
		"203.0.113.12": statusHost{machineID: statusWorker2ID, failOpen: "run42 2026-10-19T01:02:03Z\n"},
	}
	workers := inspectWorkers(records, func(rec installer.NodeRecord) (installer.CommandRunner, error) {
		return hosts[rec.Host], nil
	})
	nodes := []k8s.NodeInfo{{Name: "server-1", IP: "203.0.113.10"}, {Name: "worker-1"}, {Name: "worker-2"}}

	reportHostChecks(&out, cluster, nodes, server, workers)

	got := out.String()
	assert.Contains(t, got, "    ✔  server-1: 1.1.1.1, 8.8.8.8, 9.9.9.9\n")
	assert.Contains(t, got, "    ✔  worker-2: 1.1.1.1, 8.8.8.8, 9.9.9.9\n")
	assert.Contains(t, got, "    ✔  server-1: nothing waiting on a restart\n")
	assert.Contains(t, got, "    ⚠  worker-1: a kernel update is pending. Reboot with 'kip node reboot worker-1'\n")
	assert.Contains(t, got, "    ✔  no read-only volumes on server-1\n", "The server is displayed by node name, like the workers.")
	assert.Contains(t, got, "    ✗  worker-1: mounted read-only: /var/lib/kubelet/pods/abc/volumes/kubernetes.io~csi/pvc-1/mount\n")
	assert.Contains(t, got, "    ✔  no read-only volumes on worker-2\n")
	assert.NotContains(t, got, "not checked on", "every node was checked")
	assert.Contains(t, got, "  Host firewall:\n    ⚠  worker-2: a firewall rollback (run run42, 2026-10-19T01:02:03Z)")
	assert.Contains(t, got, "Run 'kip node add 203.0.113.12' again with the original options to turn the firewall back on")
	assert.NotContains(t, got, "kip cluster harden", "the server has no marker")
}

func TestHostChecksReportAnUnreachableWorker(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10", BackupStorage: &config.BackupStorageRef{Mode: "external"}}
	records := statusRecords()
	server := serverTarget(cluster, statusHost{machineID: statusServerID}, nil, records)
	workers := inspectWorkers(records, func(rec installer.NodeRecord) (installer.CommandRunner, error) {
		if rec.Name == "worker-1" {
			return nil, errors.New("connection timed out")
		}
		return statusHost{machineID: statusWorker2ID}, nil
	})

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}, {Name: "worker-1"}, {Name: "worker-2"}}, server, workers)

	got := out.String()
	assert.Contains(t, got, "    ⚠  worker-1: not checked (could not reach 203.0.113.11 over SSH: connection timed out)\n")
	assert.Contains(t, got, "    ⚠  worker-1: not checked (could not reach 203.0.113.11 over SSH)\n")
	assert.Contains(t, got, "    ✔  worker-2: nothing waiting on a restart\n")
	assert.Contains(t, got, "    ✔  server-1: nothing waiting on a restart\n")
}

// An address that now answers as another machine is not the recorded worker,
// so its results would describe the wrong host.
func TestHostChecksRefuseAWorkerThatAnswersAsAnotherMachine(t *testing.T) {
	workers := inspectWorkers(statusRecords()[1:2], func(installer.NodeRecord) (installer.CommandRunner, error) {
		return statusHost{machineID: statusWorker2ID}, nil
	})
	assert.Nil(t, workers[0].runner)
	assert.Equal(t, "203.0.113.11 answers as machine "+statusWorker2ID+", not the recorded "+statusWorker1ID, workers[0].unreached)
}

// Capturing once per worker limits new SSH connections against UFW's rate limit.
func TestInspectWorkersReachesEachWorkerOnce(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	inspectWorkers(statusRecords(), func(rec installer.NodeRecord) (installer.CommandRunner, error) {
		mu.Lock()
		defer mu.Unlock()
		calls[rec.Name]++
		return statusHost{machineID: rec.MachineID}, nil
	})
	assert.Equal(t, map[string]int{"worker-1": 1, "worker-2": 1}, calls, "workers only, each once")
}

// 'kip cluster dns repair' rewrites the file on every node, so a worker's
// resolver warning offers it just as the server's does.
func TestWorkerDNSWarningsOfferTheRepairCommand(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10", DNSResolvers: []string{"192.0.2.53"}, BackupStorage: &config.BackupStorageRef{Mode: "external"}}
	records := statusRecords()[:2]
	server := serverTarget(cluster, statusHost{machineID: statusServerID}, nil, records)
	workers := inspectWorkers(records, func(installer.NodeRecord) (installer.CommandRunner, error) {
		return statusHost{machineID: statusWorker1ID}, nil
	})

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}, {Name: "worker-1"}}, server, workers)

	got := out.String()
	assert.Contains(t, got, "    ⚠  worker-1: live resolvers (1.1.1.1, 8.8.8.8, 9.9.9.9) differ from the configured set (192.0.2.53)\n"+
		"       Run 'kip cluster dns repair' to restore "+installer.ResolvConfPath()+"\n")
	assert.Equal(t, 2, strings.Count(got, "Run 'kip cluster dns repair' to restore"), "the repair command restores the file on the server and every worker")
	assert.NotContains(t, got, "repairs the server only")
}

func TestStatusChecksOperatorAccessOnEveryWorker(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10", BackupStorage: &config.BackupStorageRef{Mode: "external"}}
	records := statusRecords()[:2]
	server := serverTarget(cluster, statusHost{machineID: statusServerID}, nil, records)
	workers := inspectWorkers(records, func(installer.NodeRecord) (installer.CommandRunner, error) {
		return statusHost{machineID: statusWorker1ID}, nil
	})

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}, {Name: "worker-1"}}, server, workers)

	_, access, found := strings.Cut(out.String(), "Operator access:")
	require.True(t, found)
	assert.Contains(t, access, "server-1: open to every address")
	assert.Contains(t, access, "worker-1: open to every address")
}

// The server being unreachable over SSH says nothing about the workers: they
// are still checked, from records read through the API.
func TestWorkersAreCheckedWhenTheServerIsUnreachable(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, nil, errors.New("connection refused"), nil)
	workers := inspectWorkers(statusRecords(), func(rec installer.NodeRecord) (installer.CommandRunner, error) {
		return statusHost{machineID: rec.MachineID}, nil
	})

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1", IP: "203.0.113.10"}, {Name: "worker-1"}, {Name: "worker-2"}, {Name: "stray"}}, server, workers)

	got := out.String()
	assert.Contains(t, got, "    ⚠  203.0.113.10: not checked (could not reach the host over SSH: connection refused)\n")
	assert.Contains(t, got, "    ✔  worker-2: nothing waiting on a restart\n")
	assert.Contains(t, got, "    ⚠  not checked on stray")
}

func TestHostChecksWarnWhenTheKernelBlocksContainerSignals(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, statusHost{machineID: statusServerID,
		kernel: "running=7.0.0-42-generic\ninstalled=7.0.0-38-generic\ninstalled=7.0.0-42-generic\ndenials=460\n"}, nil, nil)

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}}, server, nil)

	assert.Contains(t, out.String(), "  Kernel:\n"+
		"    ⚠  kernel 7.0.0-42-generic blocks signals inside containers (460 AppArmor denials since boot)\n"+
		"       Programs in containers can hang, and Postgres, MySQL, and MongoDB services may never start.\n"+
		"       Run 'kip upgrade --k3s', then 'kip node reboot'. If signals are still blocked inside containers, pin a kernel that worked before with 'kip node kernel pin <version>' and reboot again. Installed: 7.0.0-38-generic, 7.0.0-42-generic\n\n")
}

// An installed pin that differs from the running kernel calls for a reboot.
func TestHostChecksAskForTheRebootAfterAPinOnABlockingKernel(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, statusHost{machineID: statusServerID,
		kernel: "running=7.0.0-42-generic\npinned=7.0.0-38-generic\ninstalled=7.0.0-38-generic\ninstalled=7.0.0-42-generic\ndenials=460\n"}, nil, nil)

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}}, server, nil)

	assert.Contains(t, out.String(), "       Kernel 7.0.0-38-generic is pinned. Run 'kip node reboot' to boot it. Installed: 7.0.0-38-generic, 7.0.0-42-generic\n")
	assert.NotContains(t, out.String(), "kip upgrade --k3s")
}

func TestHostChecksNameAPinnedKernelThatIsGone(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, statusHost{machineID: statusServerID,
		kernel: "running=7.0.0-43-generic\npinned=7.0.0-38-generic\ninstalled=7.0.0-43-generic\ndenials=0\n"}, nil, nil)

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}}, server, nil)

	assert.Contains(t, out.String(), "    ⚠  running 7.0.0-43-generic. Pinned kernel 7.0.0-38-generic is no longer installed. Pin an installed kernel with 'kip node kernel pin <version>', or run 'kip node kernel unpin'\n")
}

func TestAPinnedKernelIsNotAPendingUpdate(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, statusHost{machineID: statusServerID, pending: "NEEDRESTART-KSTA: 3\n",
		kernel: "running=7.0.0-38-generic\npinned=7.0.0-38-generic\ninstalled=7.0.0-38-generic\ninstalled=7.0.0-42-generic\ndenials=0\n"}, nil, nil)

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}}, server, nil)

	got := out.String()
	assert.Contains(t, got, "  Kernel:\n    ✔  7.0.0-38-generic, pinned with 'kip node kernel pin'\n\n")
	assert.Contains(t, got, "  Pending restarts:\n    ✔  nothing waiting on a restart\n\n",
		"the newer kernel stays installed while the pin holds")
}

func TestAPinThatHasNotBootedYetAsksForAReboot(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, statusHost{machineID: statusServerID,
		kernel: "running=7.0.0-42-generic\npinned=7.0.0-38-generic\ninstalled=7.0.0-38-generic\ninstalled=7.0.0-42-generic\ndenials=0\n"}, nil, nil)

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}}, server, nil)

	assert.Contains(t, out.String(), "    ⚠  running 7.0.0-42-generic. Kernel 7.0.0-38-generic is pinned. Run 'kip node reboot' to boot it\n")
}

// kernelCountingHost counts how often a host is asked for its kernel state.
type kernelCountingHost struct {
	statusHost
	reads *int
}

func (h kernelCountingHost) Run(cmd string) (string, error) {
	if strings.Contains(cmd, "uname -r") {
		*h.reads++
	}
	return h.statusHost.Run(cmd)
}

func (h kernelCountingHost) RunStdin(cmd string, _ io.Reader) (string, error) { return h.Run(cmd) }

// Each host's kernel log is scanned once, though both the Kernel and the
// Pending restarts sections use the result.
func TestHostChecksReadEachKernelOnce(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	records := statusRecords()[:2]
	pinned := "running=7.0.0-38-generic\npinned=7.0.0-38-generic\ninstalled=7.0.0-38-generic\ninstalled=7.0.0-42-generic\ndenials=0\n"
	var serverReads, workerReads int
	server := serverTarget(cluster, kernelCountingHost{statusHost{machineID: statusServerID, pending: "NEEDRESTART-KSTA: 3\n", kernel: pinned}, &serverReads}, nil, records)
	worker := kernelCountingHost{statusHost{machineID: statusWorker1ID, pending: "NEEDRESTART-KSTA: 3\n", kernel: pinned}, &workerReads}
	workers := inspectWorkers(records, func(installer.NodeRecord) (installer.CommandRunner, error) { return worker, nil })

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1", IP: "203.0.113.10"}, {Name: "worker-1"}}, server, workers)

	assert.Equal(t, 1, serverReads, "server kernel reads")
	assert.Equal(t, 1, workerReads, "worker kernel reads")
	assert.Contains(t, out.String(), "    ✔  worker-1: nothing waiting on a restart\n", "the pin still hides the newer kernel")
}

func TestHostChecksReportMemoryHeadroom(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, statusHost{machineID: statusServerID}, nil, nil)

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}}, server, nil)

	assert.Contains(t, out.String(), "  Memory:\n    ✔  2.1 GiB of 7.6 GiB available\n\n")
}

func TestHostChecksWarnWhenMemoryIsShortAndStalling(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, statusHost{machineID: statusServerID, memory: memoryShort}, nil, nil)

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}}, server, nil)

	got := out.String()
	assert.Contains(t, got, "    ⚠  340 MiB of 7.6 GiB available (4%)\n")
	assert.Contains(t, got, "    ⚠  all active tasks waited on memory simultaneously for 8.3% of the time on average over the last 5 minutes\n")
	assert.Contains(t, got, "kip platform profile set")
	assert.Contains(t, got, "kip platform disable prometheus")
	assert.Contains(t, got, "--memory-limit")
	assert.Equal(t, 1, strings.Count(got, "kip platform profile set"), "the advice is printed once")
	assert.Less(t, strings.Index(got, "kip platform disable prometheus"), strings.Index(got, "kip platform profile set"),
		"turning monitoring off restarts nothing, so it comes first")
}

func TestHostChecksWarnWhenMemoryStallsWithRoomLeft(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, statusHost{machineID: statusServerID, memory: memoryStallingOnly}, nil, nil)

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}}, server, nil)

	got := out.String()
	assert.Contains(t, got, "    ✔  2.1 GiB of 7.6 GiB available\n", "enough memory is available")
	assert.Contains(t, got, "    ⚠  all active tasks waited on memory simultaneously for 1.2% of the time on average over the last 5 minutes\n")
	assert.Contains(t, got, "its own memory limit")
	assert.NotContains(t, got, "kip platform profile set", "freeing node memory does not help an app at its own limit")
}

// One node short of memory and another stalling with room left need both
// pieces of advice.
func TestHostChecksAdviseOnEachMemoryProblem(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	records := statusRecords()[:2]
	server := serverTarget(cluster, statusHost{machineID: statusServerID, memory: memoryShort}, nil, records)
	workers := inspectWorkers(records, func(installer.NodeRecord) (installer.CommandRunner, error) {
		return statusHost{machineID: statusWorker1ID, memory: memoryStallingOnly}, nil
	})

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}, {Name: "worker-1"}}, server, workers)

	got := out.String()
	assert.Contains(t, got, "kip platform profile set")
	assert.Contains(t, got, "its own memory limit")
}

// TestMemoryFallbackSkipsOnlyAnAccessDenial checks that Forbidden skips the memory
// check because access was denied and the caller may lack the host's SSH key.
// Unauthorized retains the check because the identity provider may be short of memory.
func TestMemoryFallbackSkipsOnlyAnAccessDenial(t *testing.T) {
	nodes := schema.GroupResource{Resource: "nodes"}
	assert.False(t, memoryMayExplain(fmt.Errorf("listing nodes: %w", apierrors.NewForbidden(nodes, "", errors.New("no RBAC")))))
	assert.True(t, memoryMayExplain(fmt.Errorf("listing nodes: %w", apierrors.NewUnauthorized("expired"))),
		"a token check can fail because the identity provider is starved too")
	assert.True(t, memoryMayExplain(fmt.Errorf("listing nodes: %w", context.DeadlineExceeded)))
	assert.True(t, memoryMayExplain(errors.New("connection refused")))
}

// The server memory section can render with host data alone, so it remains
// useful when the node list is unavailable.
func TestServerMemoryIsReportedWhenTheAPIDoesNotAnswer(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}

	reportMemorySection(&out, []hostTarget{serverTarget(cluster, statusHost{machineID: statusServerID, memory: memoryShort}, nil, nil)})

	assert.True(t, strings.HasPrefix(out.String(), "  Memory:\n    ⚠  340 MiB of 7.6 GiB available (4%)\n"), out.String())
}

func TestHostChecksWarnOnLowMemoryWithoutPressureData(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, statusHost{machineID: statusServerID, memory: memoryLowNoPSI}, nil, nil)

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}}, server, nil)

	got := out.String()
	assert.Contains(t, got, "    ⚠  340 MiB of 7.6 GiB available (4%)\n")
	assert.NotContains(t, got, "waited on memory")
}

func TestHostChecksReportMemoryOnEveryWorker(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10", BackupStorage: &config.BackupStorageRef{Mode: "external"}}
	records := statusRecords()
	server := serverTarget(cluster, statusHost{machineID: statusServerID}, nil, records)
	hosts := map[string]installer.CommandRunner{
		"203.0.113.11": statusHost{machineID: statusWorker1ID, memory: memoryShort},
		"203.0.113.12": statusHost{machineID: statusWorker2ID, memory: memoryShort},
	}
	workers := inspectWorkers(records, func(rec installer.NodeRecord) (installer.CommandRunner, error) {
		return hosts[rec.Host], nil
	})

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}, {Name: "worker-1"}, {Name: "worker-2"}}, server, workers)

	got := out.String()
	assert.Contains(t, got, "    ✔  server-1: 2.1 GiB of 7.6 GiB available\n")
	assert.Contains(t, got, "    ⚠  worker-1: 340 MiB of 7.6 GiB available (4%)\n")
	assert.Contains(t, got, "    ⚠  worker-2: 340 MiB of 7.6 GiB available (4%)\n")
	assert.Equal(t, 1, strings.Count(got, "kip platform profile set"), "the advice is printed once for all nodes")
}

func TestHostChecksReportAnUnreadableMemoryState(t *testing.T) {
	var out bytes.Buffer
	cluster := &config.Cluster{Host: "203.0.113.10"}
	server := serverTarget(cluster, statusHost{machineID: statusServerID, memory: "awk: cannot open /proc/meminfo\n"}, nil, nil)

	reportHostChecks(&out, cluster, []k8s.NodeInfo{{Name: "server-1"}}, server, nil)

	assert.Contains(t, out.String(), "  Memory:\n    ⚠  not checked (reading the memory state: MemTotal or MemAvailable missing from /proc/meminfo)\n\n")
}
