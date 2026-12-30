package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/getkipper/kipper/controller/pkg/consistentdump"
	"github.com/getkipper/kipper/kip/internal/k8s"
	"github.com/getkipper/kipper/kip/internal/service"
)

var serviceRestoreDumpCmd = &cobra.Command{
	Use:   "restore-dump <service> --to <target>",
	Short: "Restore a consistent Postgres or MySQL dump from a backup into a separate empty service",
	Long: `Restores a consistent dump from a Postgres or MySQL backup into a separate
service of the same type in the same namespace. Create the empty target with
kip service add <type> --name <target>. Bind apps only after the restore finishes.

First, kip restores only the source service's pod, credentials, TLS objects,
and data and dump volumes into the isolated namespace kipper-restore-drill.
It verifies the manifest and checksums, then streams the dump through the
Kubernetes API to the target. To protect existing data, kip checks that the
target is empty before the restore and again just before the first load.

Postgres requires every connectable, non-template database to be free of user
tables. It loads each database in one transaction. Row counts must match the
counts recorded with the dump. The target user owns all restored objects.
Apps connect as this user through their bindings.

MySQL requires empty user databases and skips system schemas. It loads all user
databases from one dump. The target must contain exactly the recorded tables,
views, routines, triggers, and events. One-time events and recurring events
with an end date may be missing because MySQL drops them by default when
they expire. Events with ON COMPLETION PRESERVE must still be present.
Keep other clients off the target until the restore finishes because kip
cannot detect changes to rows. MySQL cannot roll back a failed load. Retry
with a new, empty service under a different name.

Neither engine restores accounts or grants. For MySQL, kip lists any missing
accounts that restored views, routines, triggers, or events run as. It pauses
the event scheduler during the load and resumes it only if it was on before
the restore and all checks pass.`,
	Example: `  kip service restore-dump mydb --to mydb-restored
  kip service restore-dump mydb --to mydb-restored --backup velero-daily-apps-20261019030050`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		return reportInterrupt(runServiceRestoreDump(cmd, args))
	},
}

func init() {
	serviceRestoreDumpCmd.Flags().String("to", "", "empty service of the same type to restore into (required)")
	serviceRestoreDumpCmd.Flags().String("backup", "", "backup to restore from (default: the latest completed backup that covers the namespace)")
	serviceRestoreDumpCmd.Flags().Bool("allow-partial", false, "also accept a PartiallyFailed backup, for example if another service's dump failed")
	serviceRestoreDumpCmd.Flags().String("project", "default", "project namespace")
	serviceRestoreDumpCmd.Flags().String("environment", "", "target environment")
	_ = serviceRestoreDumpCmd.MarkFlagRequired("to")
	serviceCmd.AddCommand(serviceRestoreDumpCmd)
}

type dumpEntry struct {
	Database string
	File     string
	SHA256   string
}

var dumpFilePattern = regexp.MustCompile(`^[0-9]+\.dump$`)

// parseDumpManifest reads the backup hook's manifest. It returns an error
// unless the manifest is complete, names at least one database, and records
// a successful dump with a checksum for each.
func parseDumpManifest(manifest string) ([]dumpEntry, error) {
	lines := strings.Split(strings.TrimRight(manifest, "\n"), "\n")
	if len(lines) == 0 || lines[0] != "format\tkipper-dump/1" {
		return nil, errors.New("the dump manifest has an unknown format")
	}
	if err := requireCompleteDump(manifest); err != nil {
		return nil, err
	}
	var entries []dumpEntry
	for _, line := range lines {
		if !strings.HasPrefix(line, "database\t") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 6 || !dumpFilePattern.MatchString(f[2]) || f[3] != "0" || len(f[5]) != 64 {
			return nil, fmt.Errorf("the dump manifest records no usable dump in line %q", line)
		}
		entries = append(entries, dumpEntry{Database: f[1], File: f[2], SHA256: f[5]})
	}
	if len(entries) == 0 {
		return nil, errors.New("the dump manifest names no database")
	}
	return entries, nil
}

// requireCompleteDump checks the final line for a completion marker.
// If the line records a failure reason, the error includes it.
func requireCompleteDump(manifest string) error {
	lines := strings.Split(strings.TrimRight(manifest, "\n"), "\n")
	last := lines[len(lines)-1]
	if last == "complete\ttrue" {
		return nil
	}
	if reason, ok := strings.CutPrefix(last, "error\t"); ok {
		return fmt.Errorf("the consistent dump in this backup is incomplete: %s", reason)
	}
	return errors.New("the consistent dump in this backup is incomplete")
}

// postgresTablesScript lists connectable, non-template databases with user
// tables, one per line. On success, empty output means those databases have
// no user tables.
const postgresTablesScript = `U="${POSTGRES_USER:-postgres}"
dbs=$(psql -U "$U" -d postgres -XAtq -v ON_ERROR_STOP=1 -c "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate") || exit 1
printf '%s\n' "$dbs" | while IFS= read -r db; do
  [ -n "$db" ] || continue
  n=$(PGDATABASE="$db" psql -U "$U" -XAtq -v ON_ERROR_STOP=1 -c "SELECT count(*) FROM pg_tables WHERE schemaname NOT IN ('pg_catalog', 'information_schema')") || exit 1
  [ "$n" = 0 ] || printf '%s\n' "$db"
done`

// createDatabaseScript creates the database named by $1 from template0 unless
// it already exists. psql quotes the name as an SQL identifier.
const createDatabaseScript = `psql -U "${POSTGRES_USER:-postgres}" -d postgres -XAtq -v ON_ERROR_STOP=1 -v db="$1" <<'SQL'
SELECT format('CREATE DATABASE %I TEMPLATE template0', :'db') WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = :'db') \gexec
SQL`

// loadDumpScript restores the custom-format dump on stdin into the database
// whose connection string is $1, in one transaction that a truncated or failing
// dump rolls back. Ownership and grants from the dump are skipped, so every
// restored object belongs to the connecting user.
const loadDumpScript = `pg_restore -U "${POSTGRES_USER:-postgres}" --no-owner --no-acl --single-transaction --exit-on-error -d "$1"`

// databaseConnString names a database in libpq's key-value form, which takes
// the name literally even if it contains "=" or resembles a connection URI.
func databaseConnString(name string) string {
	return "dbname='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(name) + "'"
}

// countRowsScript runs dumpCountSQL from stdin in the database named by $1.
const countRowsScript = `PGDATABASE="$1" psql -U "${POSTGRES_USER:-postgres}" -XAtq -v ON_ERROR_STOP=1`

func runServiceRestoreDump(cmd *cobra.Command, args []string) error {
	source := args[0]
	target, _ := cmd.Flags().GetString("to")
	backupName, _ := cmd.Flags().GetString("backup")
	allowPartial, _ := cmd.Flags().GetBool("allow-partial")
	if target == source {
		return errors.New("the restore target specified by --to must differ from the source service")
	}
	namespace := resolveServiceNamespace(cmd)
	flags := selectionFlags(cmd)

	cluster, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	clientset := k8sClient.Clientset()
	dyn := k8sClient.Dynamic()
	if !backupsConfiguredOn(ctx, dyn) {
		return errBackupsNotConfigured
	}

	kubeconfig, err := k8s.RESTConfig(cluster)
	if err != nil {
		return err
	}
	execClient, err := kubernetes.NewForConfig(k8s.WithoutPodSecurityWarnings(kubeconfig))
	if err != nil {
		return fmt.Errorf("creating the Kubernetes client: %w", err)
	}
	targetPod, engine, err := readyTargetPod(ctx, clientset, dyn, namespace, target, flags)
	if err != nil {
		return err
	}
	var restorer dumpRestorer = &postgresRestorer{}
	if engine == "mysql" {
		restorer = &mysqlRestorer{flags: flags}
	}
	dst := podExec(execClient, kubeconfig, namespace, targetPod.Name, workloadContainerName(targetPod, target))
	if err := restorer.requireEmpty(ctx, dst, target); err != nil {
		return err
	}

	if err := refuseLeftoverDrill(ctx, clientset, namespace); err != nil {
		return err
	}
	backup, err := chooseDrillBackup(ctx, dyn, namespace, backupName, allowPartial)
	if err != nil {
		return err
	}
	fmt.Printf("\n  Restoring the dump of %s from backup %s (completed %s) into %s\n", source, backup.GetName(), completionTime(backup), target)

	drill, err := createDrillNamespace(ctx, clientset)
	if err != nil {
		return err
	}
	var restoreName string
	defer func() {
		if err := finishDrill(context.Background(), clientset, dyn, drill, restoreName, namespace); err != nil {
			fmt.Printf("  ⚠  %v\n", err)
		}
	}()
	pods, err := restoreIntoDrill(ctx, clientset, dyn, drill, backup, namespace, source, &restoreName)
	if err != nil {
		if drillProfileAllowed(ctx, dyn) != nil {
			return err
		}
		return withInspectHint(err, backup, namespace, false)
	}
	sourcePod := restoredServicePod(pods, source)
	if sourcePod == nil {
		return fmt.Errorf("backup %s contains no pod for service %s in namespace %s", backup.GetName(), source, namespace)
	}
	if err := requireSameEngine(sourcePod, source, target, engine); err != nil {
		return err
	}
	if err := waitForPodRunning(ctx, clientset, sourcePod.Name, 5*time.Minute); err != nil {
		return err
	}
	src := drillPodExec(execClient, kubeconfig, sourcePod, workloadContainerName(sourcePod, source))

	if err := restorer.verify(ctx, src, earliestDump(backup)); errors.Is(err, errNoDump) {
		return fmt.Errorf("%w of %s. If dumps are off, enable them with kip service update %s%s --consistent-backups. Otherwise choose another backup with --backup", err, source, source, flags)
	} else if err != nil {
		return err
	}
	// A resource-tuning restart would interrupt the restore.
	resume, err := pauseTuning(ctx, execClient, namespace, target)
	if err != nil {
		return fmt.Errorf("pausing the resource tuner of %s: %w", target, err)
	}
	defer resume()
	databases, err := restorer.load(ctx, src, dst, target)
	if err != nil {
		return err
	}
	fmt.Printf("\n  Restored %d %s into %s: %s\n", len(databases), plural(len(databases), "database", "databases"), target, strings.Join(databases, ", "))
	fmt.Printf("  Reconnect each app to its previous database with kip service bind %s <app>%s --database <name>.\n\n", target, flags)
	return nil
}

// dumpRestorer restores one engine's dump from the drill pod (src) into the
// target pod (dst).
type dumpRestorer interface {
	// requireEmpty checks the engine's empty-target rules and reports read errors.
	requireEmpty(ctx context.Context, dst podExecFunc, target string) error
	// verify checks the manifest and file checksums and saves metadata for load.
	// It returns errNoDump if the manifest is missing. The cutoff must be nonzero,
	// and the dump must have started at or after it.
	verify(ctx context.Context, src podExecFunc, earliest time.Time) error
	// load requires a successful verify. It rechecks the target, loads and checks
	// the dump, and returns the names of the restored databases.
	load(ctx context.Context, src, dst podExecFunc, target string) ([]string, error)
}

type postgresRestorer struct {
	entries []dumpEntry
}

func (r *postgresRestorer) requireEmpty(ctx context.Context, dst podExecFunc, target string) error {
	return requireEmptyPostgres(ctx, dst, target)
}

func (r *postgresRestorer) verify(ctx context.Context, src podExecFunc, earliest time.Time) error {
	text, err := readDumpManifest(ctx, src)
	if err != nil {
		return err
	}
	if r.entries, err = parseDumpManifest(text); err != nil {
		return err
	}
	if err := requireDumpFrom(text, earliest); err != nil {
		return err
	}
	return verifyDumpChecksums(ctx, src, r.entries)
}

func (r *postgresRestorer) load(ctx context.Context, src, dst podExecFunc, target string) ([]string, error) {
	var databases []string
	for _, e := range r.entries {
		databases = append(databases, e.Database)
	}
	return databases, loadDumps(ctx, src, dst, target, r.entries)
}

// selectionFlags preserves cluster, project, and environment overrides so
// suggested commands target the same service. Omitted flags use saved defaults.
func selectionFlags(cmd *cobra.Command) string {
	flags := clusterFlag()
	for _, name := range []string{"project", "environment"} {
		if f := cmd.Flag(name); f != nil && f.Changed {
			flags += fmt.Sprintf(" --%s=%s", name, f.Value)
		}
	}
	return flags
}

// readyTargetPod returns the ready pod and database engine for a supported
// target. If the pod is unavailable, the controller's TLSReady message takes
// precedence over the pod error to explain certificate or restart delays. Suggested
// commands include the caller's selection flags.
func readyTargetPod(ctx context.Context, clientset kubernetes.Interface, dyn dynamic.Interface, namespace, target, flags string) (*corev1.Pod, string, error) {
	snapshot, err := (&service.Manager{Dynamic: dyn}).Read(ctx, namespace, target)
	if errors.Is(err, service.ErrNotFound) {
		return nil, "", fmt.Errorf("target %w in %s. Create it first with kip service add <type> --name %s%s", err, namespace, target, flags)
	}
	if err != nil {
		return nil, "", fmt.Errorf("reading target service %s in %s: %w", target, namespace, err)
	}
	if !consistentdump.Supported(snapshot.Type) {
		return nil, "", fmt.Errorf("target service %s is %s. Only Postgres and MySQL services have consistent dumps", target, snapshot.Type)
	}
	pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, target+"-0", metav1.GetOptions{})
	if err == nil && podReady(pod) {
		return pod, snapshot.Type, nil
	}
	if snapshot.TLSWaiting != "" {
		return nil, "", fmt.Errorf("target service %s is not serving TLS yet: %s. Try again once kip service info %s%s shows it running", target, strings.TrimSuffix(snapshot.TLSWaiting, "."), target, flags)
	}
	if err != nil {
		return nil, "", fmt.Errorf("reading the pod of target service %s: %w", target, err)
	}
	return nil, "", fmt.Errorf("target service %s is not ready yet. Try again once kip service info %s%s shows it running", target, target, flags)
}

// loadDumps rechecks that the target has no user tables before loading the dumps,
// because an app may have been bound and created tables during the backup restore.
func loadDumps(ctx context.Context, src, dst podExecFunc, target string, entries []dumpEntry) error {
	if err := requireEmptyPostgres(ctx, dst, target); err != nil {
		return err
	}
	for _, e := range entries {
		tables, err := restoreDumpEntry(ctx, src, dst, e)
		if err != nil {
			return fmt.Errorf("database %s: %w. Databases listed above were restored. Use a new, empty service with another name for the next try. Delete %s once you have checked that it holds nothing you need", e.Database, err, target)
		}
		fmt.Printf("  ✔  %s: restored. Row counts match the dump's snapshot (%d %s)\n", e.Database, tables, plural(tables, "table", "tables"))
	}
	return nil
}

// restoredServicePod returns the first pod labeled with the service name,
// or nil if none matches.
func restoredServicePod(pods []corev1.Pod, service string) *corev1.Pod {
	for i := range pods {
		if pods[i].Labels["app"] == service {
			return &pods[i]
		}
	}
	return nil
}

// requireEmptyPostgres returns an error if a connectable, non-template database
// in the target has a user table or the check fails.
func requireEmptyPostgres(ctx context.Context, dst podExecFunc, target string) error {
	var stdout, stderr bytes.Buffer
	if err := dst(ctx, []string{"sh", "-c", postgresTablesScript}, nil, &stdout, &stderr); err != nil {
		return fmt.Errorf("checking that %s is empty: %w: %s", target, err, strings.TrimSpace(stderr.String()))
	}
	if used := strings.Fields(stdout.String()); len(used) > 0 {
		return fmt.Errorf("target service %s already holds tables in %s. Restore into a new, empty service", target, strings.Join(used, ", "))
	}
	return nil
}

var errNoDump = errors.New("this backup contains no consistent dump")

// requireDumpFrom requires a valid cutoff and a dump start time at or after it.
// A failed hook can leave an older dump with valid checksums on the volume.
func requireDumpFrom(manifest string, earliest time.Time) error {
	if earliest.IsZero() {
		return errors.New("the backup records no start time that kip can read. The dump may be from an earlier backup")
	}
	for _, line := range strings.Split(manifest, "\n") {
		raw, ok := strings.CutPrefix(line, "started\t")
		if !ok {
			continue
		}
		started, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return fmt.Errorf("the dump manifest has an unreadable start time %q", raw)
		}
		if started.Before(earliest) {
			return fmt.Errorf("the dump started at %s, before the backup began. The dump for this backup likely failed and Velero copied an older one. A clock difference between nodes can also cause this error. Choose another backup with --backup", raw)
		}
		return nil
	}
	return errors.New("the dump manifest has no start time")
}

func readDumpManifest(ctx context.Context, src podExecFunc) (string, error) {
	var stdout, stderr bytes.Buffer
	if err := src(ctx, []string{"cat", path.Join(drillDumpDir, "manifest")}, nil, &stdout, &stderr); err != nil {
		if strings.Contains(stderr.String(), "No such file") {
			return "", errNoDump
		}
		return "", fmt.Errorf("reading the dump manifest: %w: %s", err, lastLine(stderr.String()))
	}
	return stdout.String(), nil
}

// verifyDumpChecksums checks every dump file before anything is written to
// the target.
func verifyDumpChecksums(ctx context.Context, src podExecFunc, entries []dumpEntry) error {
	for _, e := range entries {
		var stdout, stderr bytes.Buffer
		if err := src(ctx, []string{"sha256sum", path.Join(drillDumpDir, e.File)}, nil, &stdout, &stderr); err != nil {
			return fmt.Errorf("reading the dump of %s: %w: %s", e.Database, err, strings.TrimSpace(stderr.String()))
		}
		if sum, _, _ := strings.Cut(stdout.String(), " "); sum != e.SHA256 {
			return fmt.Errorf("the dump of %s does not match its recorded checksum (%s)", e.Database, e.File)
		}
	}
	return nil
}

// restoreDumpEntry loads one database's dump into the target and compares
// its row counts with the counts recorded with the dump. It returns the
// number of tables compared.
func restoreDumpEntry(ctx context.Context, src, dst podExecFunc, e dumpEntry) (int, error) {
	var stderr bytes.Buffer
	if err := dst(ctx, []string{"sh", "-c", createDatabaseScript, "sh", e.Database}, nil, io.Discard, &stderr); err != nil {
		return 0, fmt.Errorf("creating the database: %w: %s", err, lastLine(stderr.String()))
	}

	stderrText, loadErr, err := streamDump(ctx, src, dst, e, []string{"sh", "-c", loadDumpScript, "sh", databaseConnString(e.Database)})
	if err != nil {
		return 0, err
	}
	var exitErr utilexec.ExitError
	switch {
	case loadErr != nil && errors.As(loadErr, &exitErr):
		return 0, fmt.Errorf("pg_restore failed and its transaction was rolled back: %s", lastLine(stderrText))
	case loadErr != nil:
		return 0, fmt.Errorf("the connection to the target failed during the load. Whether the database was restored is unknown: %w", loadErr)
	}

	var want, got bytes.Buffer
	stderr.Reset()
	countsFile := strings.TrimSuffix(e.File, ".dump") + ".counts"
	if err := src(ctx, []string{"cat", path.Join(drillDumpDir, countsFile)}, nil, &want, &stderr); err != nil {
		return 0, fmt.Errorf("the row counts recorded with the dump are missing: %s", lastLine(stderr.String()))
	}
	stderr.Reset()
	if err := dst(ctx, []string{"sh", "-c", countRowsScript, "sh", e.Database}, strings.NewReader(dumpCountSQL+"\n"), &got, &stderr); err != nil {
		return 0, fmt.Errorf("counting the restored rows: %w: %s", err, lastLine(stderr.String()))
	}
	wantLines, gotLines := sortedLines(want.String()), sortedLines(got.String())
	if strings.Join(wantLines, "\n") != strings.Join(gotLines, "\n") {
		return 0, errors.New("the restored row counts differ from the counts taken with the dump")
	}
	return len(wantLines), nil
}

// streamDump streams a file from the drill pod to the target's load command.
// A failed load returns the command's stderr and loadErr. After a successful
// load, err reports a read failure or checksum mismatch. The drill copy can
// change between the initial checksum check and the load.
func streamDump(ctx context.Context, src, dst podExecFunc, e dumpEntry, load []string) (stderr string, loadErr, err error) {
	reader, writer := io.Pipe()
	srcCtx, cancelSource := context.WithCancel(ctx)
	defer cancelSource()
	var readErr, loadStderr bytes.Buffer
	copied := make(chan error, 1)
	sum := sha256.New()
	go func() {
		err := src(srcCtx, []string{"cat", path.Join(drillDumpDir, e.File)}, nil, io.MultiWriter(sum, writer), &readErr)
		_ = writer.CloseWithError(err)
		copied <- err
	}()
	loadErr = dst(ctx, load, reader, io.Discard, &loadStderr)
	if loadErr != nil {
		// Cleanup can finish without reading the rest of a large dump.
		cancelSource()
		_ = reader.CloseWithError(errors.New("restore ended"))
		<-copied
		return loadStderr.String(), loadErr, nil
	}
	// The loader may stop reading early, but the checksum covers the entire file.
	_, _ = io.Copy(io.Discard, reader)
	if err := <-copied; err != nil {
		return "", nil, fmt.Errorf("reading the dump: %w: %s", err, lastLine(readErr.String()))
	}
	if hex.EncodeToString(sum.Sum(nil)) != e.SHA256 {
		return "", nil, fmt.Errorf("the dump of %s changed while kip was reading it, so the restored data may differ from this backup", e.Database)
	}
	return loadStderr.String(), nil, nil
}

func sortedLines(s string) []string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimRight(l, "\r"); l != "" {
			lines = append(lines, l)
		}
	}
	sort.Strings(lines)
	return lines
}

func requireSameEngine(sourcePod *corev1.Pod, source, target, engine string) error {
	if sourceType := sourcePod.Labels["kipper.run/service-type"]; sourceType != engine {
		return fmt.Errorf("%s was a %s service in this backup and target %s is %s. A dump restores only into a service of the same type", source, sourceType, target, engine)
	}
	return nil
}
