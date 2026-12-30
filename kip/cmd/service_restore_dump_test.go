package cmd

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/getkipper/kipper/kip/internal/config"
	"github.com/getkipper/kipper/kip/internal/manifest"
)

const goodSum = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func sumOf(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

func manifestWith(lines ...string) string {
	return "format\tkipper-dump/1\nstarted\tx\n" + strings.Join(lines, "\n") + "\nfinished\tx\ncomplete\ttrue\n"
}

func TestADumpManifestNamesEachDatabase(t *testing.T) {
	entries, err := parseDumpManifest(manifestWith(
		"database\tapp\t1.dump\t0\t42\t"+goodSum,
		"database\tweird name\t2.dump\t0\t42\t"+goodSum,
	))
	require.NoError(t, err)
	assert.Equal(t, []dumpEntry{{"app", "1.dump", goodSum}, {"weird name", "2.dump", goodSum}}, entries)
}

func TestADumpManifestWithoutEvidenceIsRefused(t *testing.T) {
	for name, manifest := range map[string]string{
		"incomplete":   "format\tkipper-dump/1\ndatabase\tapp\t1.dump\t0\t42\t" + goodSum + "\ncomplete\tfalse\n",
		"failed dump":  manifestWith("database\tapp\t1.dump\t1\t42\t" + goodSum),
		"no checksum":  manifestWith("database\tapp\t1.dump\t0\t0\t"),
		"odd file":     manifestWith("database\tapp\t../x.dump\t0\t42\t" + goodSum),
		"no databases": manifestWith(),
		"other format": "format\tother/2\ncomplete\ttrue\n",
		"empty":        "",
	} {
		_, err := parseDumpManifest(manifest)
		assert.Error(t, err, name)
	}
}

func TestDatabaseNamesReachPgRestoreLiterally(t *testing.T) {
	assert.Equal(t, `dbname='app'`, databaseConnString("app"))
	assert.Equal(t, `dbname='host=evil dbname=x'`, databaseConnString("host=evil dbname=x"))
	assert.Equal(t, `dbname='it\'s \\ here'`, databaseConnString(`it's \ here`))
}

// fakePostgres simulates the drill pod (src) and the target pod (dst).
type fakePostgres struct {
	dump, counts, restoredCounts string
	loaded                       string
	loadErr, catErr              error
	created                      []string
}

func (f *fakePostgres) src(_ context.Context, command []string, _ io.Reader, stdout, stderr io.Writer) error {
	switch {
	case command[0] == "cat" && strings.HasSuffix(command[1], ".dump"):
		if f.catErr != nil {
			_, _ = io.WriteString(stderr, "read error")
			return f.catErr
		}
		_, _ = io.WriteString(stdout, f.dump)
	case command[0] == "cat" && strings.HasSuffix(command[1], ".counts"):
		_, _ = io.WriteString(stdout, f.counts)
	default:
		return fmt.Errorf("unexpected source command %v", command)
	}
	return nil
}

func (f *fakePostgres) dst(_ context.Context, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
	switch command[2] {
	case createDatabaseScript:
		f.created = append(f.created, command[4])
	case loadDumpScript:
		b, _ := io.ReadAll(stdin)
		f.loaded = string(b)
		if f.loadErr != nil {
			_, _ = io.WriteString(stderr, "pg_restore: error: relation exists")
			return f.loadErr
		}
	case countRowsScript:
		_, _ = io.WriteString(stdout, f.restoredCounts)
	default:
		return fmt.Errorf("unexpected target command %v", command)
	}
	return nil
}

func TestADumpIsStreamedIntoTheTargetAndItsRowsCompared(t *testing.T) {
	f := &fakePostgres{dump: "PGDMP-bytes", counts: "public.b|2\npublic.a|1\n", restoredCounts: "public.a|1\npublic.b|2\n"}

	tables, err := restoreDumpEntry(context.Background(), f.src, f.dst, dumpEntry{"app", "1.dump", sumOf("PGDMP-bytes")})

	require.NoError(t, err)
	assert.Equal(t, 2, tables)
	assert.Equal(t, "PGDMP-bytes", f.loaded)
	assert.Equal(t, []string{"app"}, f.created)
}

func TestDifferentRowCountsFailTheRestore(t *testing.T) {
	f := &fakePostgres{dump: "x", counts: "public.a|1\n", restoredCounts: "public.a|0\n"}
	_, err := restoreDumpEntry(context.Background(), f.src, f.dst, dumpEntry{"app", "1.dump", sumOf("x")})
	assert.ErrorContains(t, err, "row counts differ")
}

func TestAFailedLoadIsReportedWithPgRestoresReason(t *testing.T) {
	f := &fakePostgres{dump: "x", loadErr: utilexec.CodeExitError{Err: errors.New("exit 1"), Code: 1}}
	_, err := restoreDumpEntry(context.Background(), f.src, f.dst, dumpEntry{"app", "1.dump", goodSum})
	assert.ErrorContains(t, err, "relation exists")
	assert.ErrorContains(t, err, "rolled back")
}

func TestALostConnectionNeverClaimsARollback(t *testing.T) {
	f := &fakePostgres{dump: "x", loadErr: errors.New("stream reset by peer")}
	_, err := restoreDumpEntry(context.Background(), f.src, f.dst, dumpEntry{"app", "1.dump", goodSum})
	assert.ErrorContains(t, err, "unknown")
	assert.NotContains(t, err.Error(), "rolled back")
}

func TestAFailedLoadStopsTheSourceStream(t *testing.T) {
	src := func(ctx context.Context, command []string, _ io.Reader, _, _ io.Writer) error {
		// Simulate a large dump that keeps streaming until cancelled.
		<-ctx.Done()
		return ctx.Err()
	}
	dst := func(_ context.Context, command []string, _ io.Reader, _, _ io.Writer) error {
		if command[2] == loadDumpScript {
			return utilexec.CodeExitError{Err: errors.New("exit 1"), Code: 1}
		}
		return nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := restoreDumpEntry(context.Background(), src, dst, dumpEntry{"app", "1.dump", goodSum})
		done <- err
	}()
	select {
	case err := <-done:
		assert.ErrorContains(t, err, "pg_restore failed")
	case <-time.After(5 * time.Second):
		t.Fatal("a failed load waited for the source stream to finish")
	}
}

func TestARestoreWhoseSubmissionFailedIsStillChecked(t *testing.T) {
	clientset := kubefake.NewClientset()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(k8sruntime.NewScheme(), map[schema.GroupVersionResource]string{restoreGVR: "RestoreList"})
	dyn.PrependReactor("create", "restores", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, errors.New("timeout awaiting response")
	})
	backup := &unstructured.Unstructured{}
	backup.SetName("b1")
	var restoreName string

	_, err := restoreIntoDrill(context.Background(), clientset, dyn, &corev1.Namespace{}, backup, "blog-prod", "", &restoreName)

	require.Error(t, err)
	assert.NotEmpty(t, restoreName, "cleanup must ask Velero about a restore that may have been accepted")
}

func TestAFailedReadIsReportedEvenWhenTheLoadSucceeds(t *testing.T) {
	f := &fakePostgres{catErr: errors.New("stream reset"), counts: "", restoredCounts: ""}
	_, err := restoreDumpEntry(context.Background(), f.src, f.dst, dumpEntry{"app", "1.dump", goodSum})
	assert.ErrorContains(t, err, "reading the dump")
}

func TestADumpThatChangesWhileItIsReadFailsTheRestore(t *testing.T) {
	f := &fakePostgres{dump: "another backup's dump", counts: "public.a|1\n", restoredCounts: "public.a|1\n"}
	_, err := restoreDumpEntry(context.Background(), f.src, f.dst, dumpEntry{"app", "1.dump", sumOf("x")})
	assert.ErrorContains(t, err, "changed while kip was reading it")
}

func TestADumpLeftByAnEarlierBackupIsRefused(t *testing.T) {
	started := time.Date(2026, 10, 19, 3, 0, 0, 0, time.UTC)
	manifest := func(at string) string { return "format\tkipper-dump/1\nstarted\t" + at + "\ncomplete\ttrue\n" }
	require.NoError(t, requireDumpFrom(manifest("2026-10-19T03:02:00Z"), started))
	require.NoError(t, requireDumpFrom(manifest("2026-10-19T03:00:00Z"), started))
	require.ErrorContains(t, requireDumpFrom(manifest("2026-10-19T02:59:59Z"), started), "copied an older one")
	require.ErrorContains(t, requireDumpFrom(manifest("2026-10-18T03:02:00Z"), started), "copied an older one")
	require.ErrorContains(t, requireDumpFrom(manifest("soon"), started), "unreadable start time")
	require.ErrorContains(t, requireDumpFrom("format\tkipper-dump/1\n", started), "no start time")
	require.ErrorContains(t, requireDumpFrom(manifest("2026-10-19T03:02:00Z"), time.Time{}), "records no start time")

	backup := func(phase, start string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"status": map[string]interface{}{"phase": phase, "startTimestamp": start}}}
	}
	assert.Equal(t, started.Add(-dumpClockSkew), earliestDump(backup("Completed", "2026-10-19T03:00:00Z")), "the clocks of two nodes may differ")
	assert.Equal(t, started, earliestDump(backup("PartiallyFailed", "2026-10-19T03:00:00Z")), "a dump from minutes earlier may belong to another backup")
	assert.True(t, earliestDump(backup("Completed", "")).IsZero())
}

func TestALoadThatEndsEarlyStillVerifiesTheWholeDump(t *testing.T) {
	dump := strings.Repeat("dump", 100_000)
	load := func(sum string, sourceErr error) error {
		src := func(_ context.Context, _ []string, _ io.Reader, stdout, _ io.Writer) error {
			if _, err := io.WriteString(stdout, dump); err != nil {
				return err
			}
			return sourceErr
		}
		dst := func(_ context.Context, _ []string, stdin io.Reader, _, _ io.Writer) error {
			_, err := io.ReadFull(stdin, make([]byte, 10))
			return err
		}
		_, loadErr, err := streamDump(context.Background(), src, dst, dumpEntry{"app", "1.dump", sum}, nil)
		require.NoError(t, loadErr)
		return err
	}
	require.NoError(t, load(sumOf(dump), nil))
	require.ErrorContains(t, load(goodSum, nil), "changed while kip was reading it")
	require.ErrorContains(t, load(sumOf(dump), errors.New("connection reset")), "reading the dump: connection reset")
}

func TestAChecksumMismatchStopsBeforeTheTargetIsTouched(t *testing.T) {
	src := func(_ context.Context, command []string, _ io.Reader, stdout, _ io.Writer) error {
		_, _ = io.WriteString(stdout, strings.Repeat("b", 64)+"  "+command[1]+"\n")
		return nil
	}
	err := verifyDumpChecksums(context.Background(), src, []dumpEntry{{"app", "1.dump", goodSum}})
	assert.ErrorContains(t, err, "checksum")
}

func runTablesScript(t *testing.T, tables map[string]string) (string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the script runs in a Linux container")
	}
	bin := t.TempDir()
	var cases strings.Builder
	for db, n := range tables {
		fmt.Fprintf(&cases, "  '%s') echo %s;;\n", db, n)
	}
	psql := "#!/bin/sh\ncase \"$*\" in *pg_database*) printf '%s\\n' app 'my db'; exit 0;; esac\ncase \"$PGDATABASE\" in\n" + cases.String() + "  *) exit 2;;\nesac\n"
	//nolint:gosec // G306: the stub stands in for psql on PATH, so it has to be executable.
	require.NoError(t, os.WriteFile(filepath.Join(bin, "psql"), []byte(psql), 0o700))
	cmd := exec.Command("sh", "-c", postgresTablesScript) //nolint:gosec // This test executes a fixed script with a stubbed tool.
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	out, err := cmd.Output()
	return string(out), err
}

func TestTheEmptinessCheckNamesDatabasesWithTables(t *testing.T) {
	out, err := runTablesScript(t, map[string]string{"app": "0", "my db": "3"})
	require.NoError(t, err)
	assert.Equal(t, "my db\n", out)

	out, err = runTablesScript(t, map[string]string{"app": "0", "my db": "0"})
	require.NoError(t, err)
	assert.Empty(t, out)
}

func TestTheEmptinessCheckFailsWhenADatabaseCannotBeCounted(t *testing.T) {
	_, err := runTablesScript(t, map[string]string{"app": "0"})
	assert.Error(t, err)
}

func restoreDumpTarget(conditions ...interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": manifest.ServiceGVR.GroupVersion().String(),
		"kind":       "Service",
		"metadata":   map[string]interface{}{"name": "db2", "namespace": "shop-prod"},
		"spec":       map[string]interface{}{"type": "postgres", "tls": "required"},
		"status":     map[string]interface{}{"conditions": conditions},
	}}
}

func restoreDumpClients(cr *unstructured.Unstructured, pods ...k8sruntime.Object) (*kubefake.Clientset, *dynamicfake.FakeDynamicClient) {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(k8sruntime.NewScheme(),
		map[schema.GroupVersionResource]string{manifest.ServiceGVR: "ServiceList"}, cr)
	return kubefake.NewClientset(pods...), dyn
}

func TestATargetWaitingForItsCertificateSaysSo(t *testing.T) {
	clientset, dyn := restoreDumpClients(restoreDumpTarget(map[string]interface{}{
		"type": "TLSReady", "status": "False", "reason": "Issuing",
		"message": "Postgres requires TLS, so startup and changes are paused until cert-manager issues its certificate",
	}))

	_, _, err := readyTargetPod(context.Background(), clientset, dyn, "shop-prod", "db2", "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "db2 is not serving TLS yet")
	assert.Contains(t, err.Error(), "until cert-manager issues its certificate")
	assert.NotContains(t, err.Error(), "not found")
}

func TestATargetRestartingToLoadItsCertificateSaysSo(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "db2-0", Namespace: "shop-prod"},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
	clientset, dyn := restoreDumpClients(restoreDumpTarget(map[string]interface{}{
		"type": "TLSReady", "status": "False", "reason": "RollingOut",
		"message": "The certificate has been issued. Once its pod restarts, Postgres will serve it using the service's configured TLS mode",
	}), pod)

	_, _, err := readyTargetPod(context.Background(), clientset, dyn, "shop-prod", "db2", "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "db2 is not serving TLS yet: The certificate has been issued")
}

func TestATargetWithoutAPodAndNoTLSWaitReportsTheMissingPod(t *testing.T) {
	clientset, dyn := restoreDumpClients(restoreDumpTarget())

	_, _, err := readyTargetPod(context.Background(), clientset, dyn, "shop-prod", "db2", "")

	assert.ErrorContains(t, err, "reading the pod of target service db2")
}

func TestOnlyAMissingTargetIsToBeCreated(t *testing.T) {
	clientset, dyn := restoreDumpClients(restoreDumpTarget())

	_, _, err := readyTargetPod(context.Background(), clientset, dyn, "shop-test", "db2", " --project=shop --environment=test")
	assert.ErrorContains(t, err, "not found in shop-test. Create it first with kip service add <type> --name db2 --project=shop --environment=test")

	for _, unreadable := range []error{
		apierrors.NewForbidden(manifest.ServiceGVR.GroupResource(), "db2", errors.New("no access")),
		apierrors.NewTimeoutError("the server timed out", 1),
	} {
		dyn.PrependReactor("get", "services", func(k8stesting.Action) (bool, k8sruntime.Object, error) { return true, nil, unreadable })
		_, _, err = readyTargetPod(context.Background(), clientset, dyn, "shop-test", "db2", "")
		require.ErrorContains(t, err, "reading target service db2 in shop-test")
		assert.NotContains(t, err.Error(), "Create it")
	}
}

func TestASuggestedCommandStaysOnTheChosenCluster(t *testing.T) {
	saved := &config.Config{CurrentCluster: "production"}
	flag := rootCmd.PersistentFlags().Lookup("cluster")
	value, changed := flag.Value.String(), flag.Changed
	t.Cleanup(func() { _, flag.Changed = flag.Value.Set(value), changed })
	for _, tc := range []struct{ env, flag, want string }{
		{"", "", "production"},
		{"lab", "", "lab"},
		{"staging", "lab", "lab"},
	} {
		t.Setenv("KIP_CLUSTER", tc.env)
		flag.Changed = tc.flag != ""
		require.NoError(t, flag.Value.Set(tc.flag))
		assert.Equal(t, tc.want, resolveClusterName(saved))
		suggested := strings.TrimPrefix(clusterFlag(), " --cluster=")

		t.Setenv("KIP_CLUSTER", "")
		flag.Changed = suggested != ""
		require.NoError(t, flag.Value.Set(suggested))
		assert.Equal(t, tc.want, resolveClusterName(saved), "the suggested command runs without the first one's environment")
	}
}

func TestASuggestedCommandActsOnTheSameProject(t *testing.T) {
	t.Setenv("KIP_CLUSTER", "")
	saved := &config.Cluster{CurrentProject: "shop", CurrentEnvironment: "prod"}
	command := func(args ...string) *cobra.Command {
		cmd := &cobra.Command{}
		cmd.Flags().String("project", "default", "")
		cmd.Flags().String("environment", "", "")
		require.NoError(t, cmd.ParseFlags(args))
		return cmd
	}
	for _, args := range [][]string{
		nil,
		{"--environment", "test"},
		{"--project", "shop"},
		{"--project", "blog", "--environment", "test"},
	} {
		cmd := command(args...)
		suggested := command(strings.Fields(selectionFlags(cmd))...)

		project, environment := resolveProjectAndEnvironment(cmd, saved)
		gotProject, gotEnvironment := resolveProjectAndEnvironment(suggested, saved)
		assert.Equal(t, []string{project, environment}, []string{gotProject, gotEnvironment}, "%v", args)
	}
}

func TestAReadyTargetPodIsReturned(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "db2-0", Namespace: "shop-prod"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "db2", Ready: true}}},
	}
	clientset, dyn := restoreDumpClients(restoreDumpTarget(), pod)

	got, _, err := readyTargetPod(context.Background(), clientset, dyn, "shop-prod", "db2", "")

	require.NoError(t, err)
	assert.Equal(t, "db2-0", got.Name)
}

func TestATargetWithoutDumpsIsRefused(t *testing.T) {
	cr := restoreDumpTarget()
	cr.Object["spec"] = map[string]interface{}{"type": "redis"}
	clientset, dyn := restoreDumpClients(cr)

	_, _, err := readyTargetPod(context.Background(), clientset, dyn, "shop-prod", "db2", "")

	assert.ErrorContains(t, err, "target service db2 is redis")
}

func TestADumpRestoresOnlyIntoTheSameEngine(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"kipper.run/service-type": "postgres"}}}

	assert.NoError(t, requireSameEngine(pod, "db", "db2", "postgres"))
	assert.EqualError(t, requireSameEngine(pod, "db", "db2", "mysql"),
		"db was a postgres service in this backup and target db2 is mysql. A dump restores only into a service of the same type")
}

func TestATargetThatGainedTablesIsRefusedBeforeTheLoad(t *testing.T) {
	f := &fakePostgres{dump: "x", counts: "public.a|1\n", restoredCounts: "public.a|1\n"}
	dst := func(ctx context.Context, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
		if command[2] == postgresTablesScript {
			_, _ = io.WriteString(stdout, "app\n")
			return nil
		}
		return f.dst(ctx, command, stdin, stdout, stderr)
	}

	err := loadDumps(context.Background(), f.src, dst, "db2", []dumpEntry{{"app", "1.dump", goodSum}})

	assert.ErrorContains(t, err, "target service db2 already holds tables in app. Restore into a new, empty service")
	assert.Empty(t, f.created, "nothing may be written to a target that is no longer empty")
	assert.Empty(t, f.loaded)
}

func TestAnEmptyTargetIsLoaded(t *testing.T) {
	f := &fakePostgres{dump: "x", counts: "public.a|1\n", restoredCounts: "public.a|1\n"}
	dst := func(ctx context.Context, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
		if command[2] == postgresTablesScript {
			return nil
		}
		return f.dst(ctx, command, stdin, stdout, stderr)
	}

	err := loadDumps(context.Background(), f.src, dst, "db2", []dumpEntry{{"app", "1.dump", sumOf("x")}})

	require.NoError(t, err)
	assert.Equal(t, "x", f.loaded)
}
