package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/getkipper/kipper/kip/internal/config"
	"github.com/getkipper/kipper/kip/internal/deployer"
	"github.com/getkipper/kipper/kip/internal/installer"
	"github.com/getkipper/kipper/kip/internal/k8s"
	"github.com/getkipper/kipper/kip/internal/ssh"
)

// rebootingHost simulates SSH downtime and delayed cluster readiness after a reboot.
type rebootingHost struct {
	calls          []string
	bootID         string
	rebooted       bool
	downReads      int
	unhealthyReads int
	backupErr      error
	confirm        bool
	configs        []ssh.Config
	healthBootIDs  []string
	apps           []appRef
	appsErr        error
	startingReads  int
	servingSince   []time.Time
}

// serverClock differs from the local test clock to catch use of the wrong clock.
var serverClock = time.Date(2026, 10, 11, 0, 58, 0, 0, time.UTC)

func (h *rebootingHost) reboot(t *testing.T) (*nodeReboot, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	clock := time.Date(2026, 10, 11, 1, 0, 0, 0, time.UTC)
	return &nodeReboot{
		Out: &out,
		Confirm: func(prompt string) (bool, error) {
			h.calls = append(h.calls, "confirm")
			return h.confirm, nil
		},
		Backup: func() (string, error) {
			h.calls = append(h.calls, "backup")
			return "before-reboot-20261011-010000", h.backupErr
		},
		SSH: ssh.Config{Host: "example.com", User: "root", KeyPath: "/keys/current"},
		BootID: func(cfg ssh.Config) (string, error) {
			h.configs = append(h.configs, cfg)
			if h.rebooted && h.downReads > 0 {
				h.downReads--
				return "", errors.New("connection refused")
			}
			return h.bootID, nil
		},
		Reboot: func(cfg ssh.Config) (time.Time, error) {
			h.configs = append(h.configs, cfg)
			h.calls = append(h.calls, "reboot")
			h.rebooted = true
			h.bootID = "new-boot"
			return serverClock, nil
		},
		Healthy: func(_ time.Duration, bootID string) (bool, string) {
			h.healthBootIDs = append(h.healthBootIDs, bootID)
			if h.unhealthyReads > 0 {
				h.unhealthyReads--
				return false, "Loki 0/1 ready"
			}
			return true, ""
		},
		Report: func(w io.Writer, cfg ssh.Config) {
			h.configs = append(h.configs, cfg)
			h.calls = append(h.calls, "report")
			_, _ = io.WriteString(w, "  Host checks\n")
		},
		ServingApps: func() ([]appRef, error) {
			h.calls = append(h.calls, "list apps")
			return h.apps, h.appsErr
		},
		NotServing: func(apps []appRef, since time.Time, _ time.Duration) ([]string, error) {
			h.servingSince = append(h.servingSince, since)
			if h.startingReads > 0 {
				h.startingReads--
				return []string{apps[0].String()}, nil
			}
			return nil, nil
		},
		Sleep:            func(d time.Duration) { clock = clock.Add(d) },
		Now:              func() time.Time { return clock },
		Probe:            30 * time.Second,
		NotRebootedAfter: 3 * time.Minute,
		Interval:         10 * time.Second,
		Timeout:          20 * time.Minute,
	}, &out
}

func TestNodeReboot(t *testing.T) {
	t.Run("a cluster without backups reboots without one and says so", func(t *testing.T) {
		h := &rebootingHost{bootID: "old-boot", confirm: true}
		r, out := h.reboot(t)
		r.NoBackups = true

		require.NoError(t, r.run("example.com", false, false))
		assert.Equal(t, []string{"confirm", "list apps", "reboot", "report"}, h.calls)
		assert.Contains(t, out.String(), "no backups")
	})

	t.Run("a cluster with read-only backup storage reboots without a backup and says why", func(t *testing.T) {
		h := &rebootingHost{bootID: "old-boot", confirm: true}
		r, out := h.reboot(t)
		r.BackupsReadOnly = true
		var toldBeforePrompt bool
		r.Confirm = func(string) (bool, error) {
			h.calls = append(h.calls, "confirm")
			toldBeforePrompt = strings.Contains(out.String(), "read-only")
			return true, nil
		}

		require.NoError(t, r.run("example.com", false, false))
		assert.Equal(t, []string{"confirm", "list apps", "reboot", "report"}, h.calls)
		assert.True(t, toldBeforePrompt, "the user learns about the missing backup before confirming")
	})

	t.Run("backs up, reboots, waits for the new boot and a healthy cluster, then reports", func(t *testing.T) {
		h := &rebootingHost{bootID: "old-boot", downReads: 6, unhealthyReads: 3, confirm: true}
		r, out := h.reboot(t)

		require.NoError(t, r.run("example.com", false, false))
		assert.Equal(t, []string{"confirm", "backup", "list apps", "reboot", "report"}, h.calls)
		assert.Contains(t, out.String(), "✔  Backup before-reboot-20261011-010000 completed")
		assert.Contains(t, out.String(), "✔  example.com is back")
		assert.Contains(t, out.String(), "✔  Every node and component is ready")
	})

	t.Run("does nothing when the operator declines", func(t *testing.T) {
		h := &rebootingHost{bootID: "old-boot", confirm: false}
		r, _ := h.reboot(t)

		require.NoError(t, r.run("example.com", false, false))
		assert.Equal(t, []string{"confirm"}, h.calls)
	})

	t.Run("skips the prompt with --yes and the backup with --skip-backup", func(t *testing.T) {
		h := &rebootingHost{bootID: "old-boot"}
		r, _ := h.reboot(t)

		require.NoError(t, r.run("example.com", true, true))
		assert.Equal(t, []string{"list apps", "reboot", "report"}, h.calls)
	})

	t.Run("does not reboot when the backup fails", func(t *testing.T) {
		h := &rebootingHost{bootID: "old-boot", confirm: true, backupErr: errors.New("backup PartiallyFailed")}
		r, _ := h.reboot(t)

		err := r.run("example.com", false, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--skip-backup")
		assert.NotContains(t, h.calls, "reboot")
	})

	t.Run("does not reboot a host it cannot reach", func(t *testing.T) {
		h := &rebootingHost{confirm: true}
		r, _ := h.reboot(t)
		r.BootID = func(ssh.Config) (string, error) { return "", errors.New("permission denied (publickey)") }

		err := r.run("example.com", true, true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "publickey")
		assert.Empty(t, h.calls)
	})

	t.Run("fails when the host does not come back in time", func(t *testing.T) {
		h := &rebootingHost{bootID: "old-boot", downReads: 1000}
		r, _ := h.reboot(t)

		err := r.run("example.com", true, true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "did not come back within 20m0s")
		assert.NotContains(t, h.calls, "report")
	})

	t.Run("names what is still not ready when the cluster does not recover in time", func(t *testing.T) {
		h := &rebootingHost{bootID: "old-boot", unhealthyReads: 1000}
		r, _ := h.reboot(t)

		err := r.run("example.com", true, true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Loki 0/1 ready")
		assert.Contains(t, h.calls, "report", "the host checks still run so the operator sees the host's state")
	})

	t.Run("waits for a changed boot id, not just a reachable host", func(t *testing.T) {
		h := &rebootingHost{bootID: "old-boot"}
		r, out := h.reboot(t)
		r.Reboot = func(ssh.Config) (time.Time, error) { h.calls = append(h.calls, "reboot"); return serverClock, nil }

		err := r.run("example.com", true, true)
		require.Error(t, err, "a host that never rebooted must not count as back")
		assert.False(t, strings.Contains(out.String(), "is back"))
	})
}

func TestNodeRebootWaitsForTheAppsThatWereServing(t *testing.T) {
	t.Run("waits until every app serving before the reboot serves again", func(t *testing.T) {
		h := &rebootingHost{bootID: "old-boot", apps: []appRef{{Namespace: "shop", Name: "api"}}, startingReads: 3}
		r, out := h.reboot(t)

		require.NoError(t, r.run("example.com", true, true))
		assert.Len(t, h.servingSince, 4)
		assert.Contains(t, out.String(), "Waiting for 1 app to become ready again")
		assert.Contains(t, out.String(), "✔  All previously ready apps are ready again")
		for _, since := range h.servingSince {
			assert.Equal(t, serverClock, since, "readiness is judged against the server's clock at the reboot")
		}
	})

	t.Run("names the apps still starting when time runs out", func(t *testing.T) {
		h := &rebootingHost{bootID: "old-boot", apps: []appRef{{Namespace: "shop", Name: "api"}}, startingReads: 1000}
		r, _ := h.reboot(t)

		err := r.run("example.com", true, true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "shop/api")
		assert.Contains(t, err.Error(), "kip app list")
		assert.Contains(t, h.calls, "report", "the host checks still run so the operator sees the host's state")
	})

	t.Run("reboots anyway, and says so, when the apps cannot be listed", func(t *testing.T) {
		h := &rebootingHost{bootID: "old-boot", appsErr: errors.New("forbidden")}
		r, out := h.reboot(t)

		require.NoError(t, r.run("example.com", true, true))
		assert.Contains(t, out.String(), "could not list apps (forbidden)")
		assert.Empty(t, h.servingSince)
	})
}

func TestNodeRebootWritesTheHostChecksToItsOutput(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot"}
	r, out := h.reboot(t)

	require.NoError(t, r.run("example.com", true, true))
	assert.Contains(t, out.String(), "Host checks")
}

func TestAppsNotServingSince(t *testing.T) {
	since := time.Date(2026, 10, 11, 1, 0, 0, 0, time.UTC)
	pod := func(ns, app string, ready bool, at time.Time) corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Labels: map[string]string{"app": app}},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodReady, Status: status, LastTransitionTime: metav1.NewTime(at),
			}}},
		}
	}
	apps := []appRef{{Namespace: "shop", Name: "api"}, {Namespace: "shop", Name: "web"}, {Namespace: "blog", Name: "api"}}

	terminating := pod("shop", "cart", true, since.Add(time.Minute))
	terminating.DeletionTimestamp = &metav1.Time{Time: since.Add(2 * time.Minute)}
	apps = append(apps, appRef{Namespace: "shop", Name: "cart"})

	waiting := appsNotServingSince(apps, []corev1.Pod{
		pod("shop", "api", true, since.Add(time.Minute)),
		pod("shop", "web", true, since.Add(-time.Hour)),
		pod("blog", "api", false, since.Add(time.Minute)),
		terminating,
		pod("shop", "cart", false, since.Add(2*time.Minute)),
	}, since, nil)

	assert.Equal(t, []string{"shop/web", "blog/api", "shop/cart"}, waiting,
		"readiness from before the reboot and a pod on its way out do not count, and namespaces stay apart")
}

func TestAppsNotServingSinceAcceptsUnchangedReadinessAwayFromTheServer(t *testing.T) {
	since := time.Date(2026, 10, 11, 1, 0, 0, 0, time.UTC)
	pod := func(app, node string) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Labels: map[string]string{"app": app}},
			Spec:       corev1.PodSpec{NodeName: node},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(since.Add(-time.Hour)),
			}}},
		}
	}
	apps := []appRef{{Namespace: "shop", Name: "on-worker"}, {Namespace: "shop", Name: "on-server"}}

	waiting := appsNotServingSince(apps, []corev1.Pod{pod("on-worker", "worker-1"), pod("on-server", "server")}, since, map[string]bool{"worker-1": true})

	assert.Equal(t, []string{"shop/on-server"}, waiting,
		"a worker pod keeps its Ready condition through a server reboot; only pods on the rebooted server need fresh readiness")
}

func TestScheduledAt(t *testing.T) {
	at, err := scheduledAt("kip-server-time=1791680000\nRunning timer as unit: kip-node-reboot-1791680000.timer\n")
	require.NoError(t, err)
	assert.Equal(t, time.Unix(1791680000, 0), at)

	at, err = scheduledAt("Running timer as unit: kip-node-reboot-1791680000.timer\nkip-server-time=1791680000\n")
	require.NoError(t, err, "stderr can arrive before stdout")
	assert.Equal(t, time.Unix(1791680000, 0), at)

	_, err = scheduledAt("Failed to start transient timer unit\n")
	require.Error(t, err)
}

func TestServingApps(t *testing.T) {
	app := func(ns, name string, ready int64) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "kipper.run/v1alpha1", "kind": "App",
			"metadata": map[string]interface{}{"name": name, "namespace": ns},
			"status":   map[string]interface{}{"readyReplicas": ready},
		}}
		return u
	}
	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{deployer.AppGVR: "AppList"},
		app("shop", "api", 2), app("shop", "stopped", 0), app("blog", "web", 1))

	apps, err := servingApps(context.Background(), dyn)
	require.NoError(t, err)
	assert.ElementsMatch(t, []appRef{{Namespace: "shop", Name: "api"}, {Namespace: "blog", Name: "web"}}, apps)
}

func TestNodeRebootUsesOneConnectionSetupThroughout(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot", downReads: 2}
	r, _ := h.reboot(t)

	require.NoError(t, r.run("example.com", true, true))
	require.NotEmpty(t, h.configs)
	for _, cfg := range h.configs {
		assert.Equal(t, "/keys/current", cfg.KeyPath, "every connection, including the final report, uses the chosen key")
	}
	assert.Contains(t, h.calls, "report")
}

func TestWaitForBackupPhase(t *testing.T) {
	phases := func(seq ...string) func(context.Context) (string, error) {
		i := 0
		return func(context.Context) (string, error) {
			p := seq[min(i, len(seq)-1)]
			i++
			return p, nil
		}
	}

	t.Run("returns once the backup completes", func(t *testing.T) {
		require.NoError(t, waitForBackupPhase(context.Background(), "b", phases("New", "InProgress", "Completed"), time.Millisecond))
	})

	t.Run("names a failed phase", func(t *testing.T) {
		err := waitForBackupPhase(context.Background(), "b", phases("InProgress", "PartiallyFailed"), time.Millisecond)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ended PartiallyFailed")
	})

	t.Run("gives up when a read stalls past the deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		stalled := func(ctx context.Context) (string, error) { <-ctx.Done(); return "", ctx.Err() }

		err := waitForBackupPhase(ctx, "b", stalled, time.Millisecond)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "did not complete in time")
		assert.Contains(t, err.Error(), "context deadline exceeded")
	})
}

func TestRebootBoundsEverySSHCommand(t *testing.T) {
	cfg, err := rebootSSHConfig(&config.Cluster{Host: "203.0.113.10"}, "/keys/override")
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, cfg.CommandTimeout, "a server still starting can accept a session and never answer it")
	assert.Equal(t, "/keys/override", cfg.KeyPath)
}

func TestHostSSHConfigHonoursTheKeyFlag(t *testing.T) {
	cluster := &config.Cluster{Host: "203.0.113.10", SSHKey: "/keys/configured"}
	cfg, err := hostSSHConfig(cluster, "/keys/override")
	require.NoError(t, err)
	assert.Equal(t, "/keys/override", cfg.KeyPath)
	assert.Equal(t, "root", cfg.User)
	assert.Contains(t, cfg.Options, "BatchMode=yes")
	cfg, err = hostSSHConfig(cluster, "")
	require.NoError(t, err)
	assert.Equal(t, "/keys/configured", cfg.KeyPath)
}

func TestNodeRebootChecksHealthAgainstTheNewBoot(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot", downReads: 2}
	r, _ := h.reboot(t)

	require.NoError(t, r.run("example.com", true, true))
	require.NotEmpty(t, h.healthBootIDs)
	for _, id := range h.healthBootIDs {
		assert.Equal(t, "new-boot", id, "readiness must be judged against the boot the reboot produced")
	}
}

func TestNodeRebootNeedsHealthTwiceInARow(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot"}
	r, _ := h.reboot(t)
	answers := []bool{true, false, true, true}
	r.Healthy = func(time.Duration, string) (bool, string) {
		ok := answers[0]
		answers = answers[1:]
		return ok, "Loki 0/1 ready"
	}

	require.NoError(t, r.run("example.com", true, true))
	assert.Empty(t, answers, "one healthy read followed by an unhealthy one must not count as recovered")
}

func TestNodeRebootStopsEarlyWhenTheServerDidNotReboot(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot"}
	r, _ := h.reboot(t)
	r.Reboot = func(ssh.Config) (time.Time, error) { h.calls = append(h.calls, "reboot"); return serverClock, nil }
	start := r.Now()

	err := r.run("example.com", true, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not reboot")
	assert.Less(t, r.Now().Sub(start), 5*time.Minute, "an unchanged boot id is reported within minutes, not after the full timeout")
}

func TestReadyAfterBoot(t *testing.T) {
	healthy := []k8s.ComponentStatus{{Name: "Traefik", Healthy: true}}

	ok, why := readyAfterBoot([]k8s.NodeInfo{{Name: "n1", Status: "Ready", BootID: "old-boot"}}, healthy, "new-boot")
	assert.False(t, ok, "a node still reporting the old boot shows status from before the reboot")
	assert.Contains(t, why, "has not reported the new boot")

	ok, why = readyAfterBoot([]k8s.NodeInfo{{Name: "n1", Status: "Ready", BootID: "new-boot"}}, []k8s.ComponentStatus{{Name: "Loki", Message: "0/1 ready"}}, "new-boot")
	assert.False(t, ok)
	assert.Equal(t, "Loki 0/1 ready", why)

	ok, _ = readyAfterBoot([]k8s.NodeInfo{{Name: "n1", Status: "Ready", BootID: "new-boot"}}, []k8s.ComponentStatus{{Name: "Promtail", Starting: true}}, "new-boot")
	assert.False(t, ok, "a component that is still starting is not ready yet")

	ok, _ = readyAfterBoot([]k8s.NodeInfo{{Name: "n1", Status: "Ready", BootID: "new-boot"}}, healthy, "new-boot")
	assert.True(t, ok)

	ok, why = readyAfterBoot([]k8s.NodeInfo{{Name: "n1", Status: "Ready", BootID: "new-boot"}, {Name: "worker-1", Status: k8s.NodeOutOfService}}, healthy, "new-boot")
	assert.True(t, ok, "a fenced worker stays down until it rejoins, so a server reboot does not wait for it: %s", why)
	ok, _ = readyAfterBoot([]k8s.NodeInfo{{Name: "n1", Status: "Ready", BootID: "new-boot"}, {Name: "worker-1", Status: "NotReady"}}, healthy, "new-boot")
	assert.False(t, ok)
}

func TestRebootCommandUsesAUnitNameOfItsOwn(t *testing.T) {
	first := rebootCommand(time.Unix(1000, 0))
	second := rebootCommand(time.Unix(2000, 0))
	assert.NotEqual(t, first, second, "a failed earlier unit must not block the next reboot")
	assert.Contains(t, first, "systemd-run --on-active=3 --unit=kip-node-reboot-1000 systemctl reboot")
}

func TestRebootWarnsAtOnceWhenTheNewKernelBlocksContainerSignals(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot", confirm: true}
	r, out := h.reboot(t)
	r.Kernel = func(ssh.Config) (installer.KernelState, error) {
		return installer.KernelState{Running: "7.0.0-42-generic", Installed: []string{"7.0.0-38-generic", "7.0.0-42-generic"}, SignalDenials: 460}, nil
	}

	require.NoError(t, r.run("example.com", true, true))

	assert.Contains(t, out.String(), "  ✔  Every node and component is ready\n"+
		"  ⚠  Kernel 7.0.0-42-generic blocks signals inside containers (460 AppArmor denials since boot).\n"+
		"     Programs in containers can hang, and Postgres, MySQL, and MongoDB services may never start.\n"+
		"     Run 'kip upgrade --k3s', then 'kip node reboot'. If signals are still blocked inside containers, pin a kernel that worked before with 'kip node kernel pin <version>' and reboot again.\n"+
		"     Installed: 7.0.0-38-generic, 7.0.0-42-generic\n")
}

func TestRebootSaysWhenThePinnedKernelDidNotBoot(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot", confirm: true}
	r, out := h.reboot(t)
	r.Kernel = func(ssh.Config) (installer.KernelState, error) {
		return installer.KernelState{Running: "7.0.0-42-generic", Pinned: "7.0.0-38-generic", Installed: []string{"7.0.0-38-generic", "7.0.0-42-generic"}}, nil
	}

	require.NoError(t, r.run("example.com", true, true))

	assert.Contains(t, out.String(), "  ⚠  Kernel 7.0.0-38-generic is pinned, but the node booted 7.0.0-42-generic. Check that no other file in /etc/default/grub.d sets GRUB_DEFAULT, then run 'kip node kernel pin 7.0.0-38-generic' again.\n")
}

// Denials appear once a container signals, which can be after the first read.
func TestRebootTimeoutReadsTheKernelAgain(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot", confirm: true, apps: []appRef{{Namespace: "shop", Name: "web"}}, startingReads: 1000}
	r, _ := h.reboot(t)
	reads := 0
	r.Kernel = func(ssh.Config) (installer.KernelState, error) {
		reads++
		if reads == 1 {
			return installer.KernelState{Running: "7.0.0-42-generic"}, nil
		}
		return installer.KernelState{Running: "7.0.0-42-generic", SignalDenials: 3}, nil
	}

	err := r.run("example.com", true, true)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Kernel 7.0.0-42-generic blocks signals inside containers.")
}

func TestRebootSaysWhenTheKernelWasNotChecked(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot", confirm: true}
	r, out := h.reboot(t)
	r.Kernel = func(ssh.Config) (installer.KernelState, error) {
		return installer.KernelState{}, fmt.Errorf("the kernel log could not be read")
	}

	require.NoError(t, r.run("example.com", true, true))

	assert.Contains(t, out.String(), "  ⚠  Kernel not checked (the kernel log could not be read)\n")
}

func TestRebootStaysQuietAboutAKernelThatLetsContainersSignal(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot", confirm: true}
	r, out := h.reboot(t)
	r.Kernel = func(ssh.Config) (installer.KernelState, error) {
		return installer.KernelState{Running: "7.0.0-38-generic"}, nil
	}

	require.NoError(t, r.run("example.com", true, true))

	assert.NotContains(t, out.String(), "blocks signals")
}

func TestRebootSaysWhenAppReadinessCouldNotBeChecked(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot", confirm: true, apps: []appRef{{Namespace: "shop", Name: "web"}}}
	r, _ := h.reboot(t)
	r.NotServing = func([]appRef, time.Time, time.Duration) ([]string, error) {
		return nil, errors.New("listing pods: timeout")
	}

	err := r.run("example.com", true, true)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not confirm app readiness within 20m0s after the reboot: listing pods: timeout. Check the apps with 'kip app list'")
}

func TestRebootNamesUnreadyServicesAndTheKernelWhenAppsStayDown(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot", confirm: true, apps: []appRef{{Namespace: "shop", Name: "web"}}, startingReads: 1000}
	r, _ := h.reboot(t)
	r.Kernel = func(ssh.Config) (installer.KernelState, error) {
		return installer.KernelState{Running: "7.0.0-42-generic", SignalDenials: 3}, nil
	}
	r.NotReadyServices = func(time.Duration) ([]string, error) { return []string{"shop/db"}, nil }

	err := r.run("example.com", true, true)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "apps have not become ready again within 20m0s after the reboot: shop/web. Check them with 'kip app list'.")
	assert.Contains(t, err.Error(), ". Services not ready: shop/db.")
	assert.Contains(t, err.Error(), "Kernel 7.0.0-42-generic blocks signals inside containers. Run 'kip upgrade --k3s', then 'kip node reboot'. If signals are still blocked inside containers, pin a kernel that worked before with 'kip node kernel pin <version>' and reboot again")
}

// Following the hint after a worker reboot must change that worker, not the server.
func TestRebootHintsTargetTheWorkerThatWasRebooted(t *testing.T) {
	h := &rebootingHost{bootID: "old-boot", confirm: true}
	r, out := h.reboot(t)
	r.WorkerHost = "203.0.113.11"
	r.Kernel = func(ssh.Config) (installer.KernelState, error) {
		return installer.KernelState{Running: "7.0.0-42-generic", SignalDenials: 3}, nil
	}

	require.NoError(t, r.run("worker-1", true, true))

	assert.Contains(t, out.String(), "Run 'kip upgrade --k3s', then 'kip node reboot 203.0.113.11'. If signals are still blocked inside containers, pin a kernel that worked before with 'kip node kernel pin <version> --host 203.0.113.11' and reboot again")
	assert.Contains(t, r.likelyCause("7.0.0-42-generic"), "Run 'kip upgrade --k3s', then 'kip node reboot 203.0.113.11'. If signals are still blocked inside containers, pin a kernel that worked before with 'kip node kernel pin <version> --host 203.0.113.11' and reboot again")
}

func TestShowKernelHintsTargetTheNodeShown(t *testing.T) {
	var out bytes.Buffer
	host := statusHost{kernel: "running=7.0.0-42-generic\ninstalled=7.0.0-42-generic\ndenials=4\n"}

	require.NoError(t, showKernel(&out, "worker-1 (203.0.113.11)", nodeTarget(&config.Cluster{Host: "203.0.113.10"}, "203.0.113.11"), host))

	assert.Contains(t, out.String(), "Run 'kip upgrade --k3s', then 'kip node reboot 203.0.113.11'. If signals are still blocked inside containers, pin a kernel that worked before with 'kip node kernel pin <version> --host 203.0.113.11' and reboot again")

	out.Reset()
	require.NoError(t, showKernel(&out, "server-1 (203.0.113.10)", nodeTarget(&config.Cluster{Host: "203.0.113.10"}, "203.0.113.10"), host))
	assert.Contains(t, out.String(), "Run 'kip upgrade --k3s', then 'kip node reboot'. If signals are still blocked inside containers, pin a kernel that worked before with 'kip node kernel pin <version>' and reboot again.")
}

func TestServicesNotReady(t *testing.T) {
	pod := func(ns, app string, ready bool) corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Labels: map[string]string{"app": app}},
			Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
		}
	}

	got := servicesNotReady([]corev1.Pod{pod("shop", "db", false), pod("shop", "cache", true), pod("blog", "db", false)})

	assert.Equal(t, []string{"shop/db", "blog/db"}, got)
}
