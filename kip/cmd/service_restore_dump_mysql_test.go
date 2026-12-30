package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/getkipper/kipper/controller/pkg/consistentdump"
)

const (
	mysqlRecorded = "database\tapp\tutf8mb4 utf8mb4_0900_ai_ci\nevent\tapp\tpurge\ntable\tapp\ta\ntable\tapp\tb\n"
	mysqlFresh    = "database\tapp\tutf8mb4 utf8mb4_0900_ai_ci\n"
)

var mysqlBackupStart = time.Date(2026, 10, 19, 3, 0, 0, 0, time.UTC)

func mysqlManifest(lines ...string) string {
	return "format\tkipper-dump-mysql/1\nstarted\t2026-10-19T03:00:00Z\n" + strings.Join(lines, "\n") + "\nfinished\tx\ncomplete\ttrue\n"
}

func TestAMySQLDumpManifestNeedsEvidence(t *testing.T) {
	objectsSum := strings.Repeat("b", 64)
	files, databases, err := parseMySQLDumpManifest(mysqlManifest("database\tapp", "database\tshop", "file\t1.sql.gz\t42\t"+goodSum, "file\tobjects\t7\t"+objectsSum))
	require.NoError(t, err)
	assert.Equal(t, []dumpEntry{
		{Database: "all databases", File: "1.sql.gz", SHA256: goodSum},
		{Database: "all databases", File: "objects", SHA256: objectsSum},
	}, files)
	assert.Equal(t, []string{"app", "shop"}, databases)

	_, _, err = parseMySQLDumpManifest("format\tkipper-dump-mysql/1\ncomplete\tfalse\nerror\ta table changed\n")
	require.ErrorContains(t, err, "incomplete: a table changed", "a failed dump's last line is its reason")

	for name, manifest := range map[string]string{
		"incomplete":      "format\tkipper-dump-mysql/1\ndatabase\tapp\nfile\t1.sql.gz\t42\t" + goodSum + "\ncomplete\tfalse\nerror\tx\n",
		"no file":         mysqlManifest("database\tapp"),
		"no checksum":     mysqlManifest("database\tapp", "file\t1.sql.gz\t42\t", "file\tobjects\t7\t"+objectsSum),
		"no object list":  mysqlManifest("database\tapp", "file\t1.sql.gz\t42\t"+goodSum),
		"other file":      mysqlManifest("database\tapp", "file\t../x.gz\t42\t"+goodSum),
		"no databases":    mysqlManifest("file\t1.sql.gz\t42\t"+goodSum, "file\tobjects\t7\t"+objectsSum),
		"postgres format": manifestWith("database\tapp\t1.dump\t0\t42\t" + goodSum),
		"empty":           "",
	} {
		_, _, err := parseMySQLDumpManifest(manifest)
		assert.Error(t, err, name)
	}
}

// fakeMySQL simulates the target pod, whose objects change once a dump is loaded.
type fakeMySQL struct {
	before, after, definers string
	loaded                  string
	loadErr                 error
	loadStderr              string
	scheduler               string
	restarted               bool
	resumed                 bool
}

func (f *fakeMySQL) dst(_ context.Context, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
	switch command[2] {
	case consistentdump.MySQLObjectsScript:
		out := f.before
		if f.loaded != "" {
			out = f.after
		}
		_, _ = io.WriteString(stdout, out)
	case consistentdump.MySQLLoadScript:
		b, _ := io.ReadAll(stdin)
		f.loaded = string(b)
		if f.loadErr != nil {
			_, _ = io.WriteString(stderr, f.loadStderr)
			return f.loadErr
		}
	case consistentdump.MySQLPauseEventsScript:
		_, _ = io.WriteString(stdout, f.scheduler+"\n")
	case consistentdump.MySQLEventSchedulerScript:
		now := "OFF"
		if f.restarted {
			now = "ON"
		}
		_, _ = io.WriteString(stdout, now+"\n")
	case consistentdump.MySQLResumeEventsScript:
		f.resumed = true
	case consistentdump.MySQLMissingDefinersScript:
		_, _ = io.WriteString(stdout, f.definers)
	default:
		return fmt.Errorf("unexpected target command %v", command)
	}
	return nil
}

var mysqlTestDump = dumpEntry{"all databases", "1.sql.gz", sumOf("gzip-bytes")}

func mysqlDumpSource(_ context.Context, _ []string, _ io.Reader, stdout, _ io.Writer) error {
	_, err := io.WriteString(stdout, "gzip-bytes")
	return err
}

func TestAMySQLDumpIsLoadedAndItsTablesCompared(t *testing.T) {
	f := &fakeMySQL{before: mysqlFresh, after: mysqlRecorded + "database\tspare\tutf8mb4 utf8mb4_bin\n", definers: "old@%\n"}
	r := &mysqlRestorer{databases: []string{"app"}, dump: mysqlTestDump, objects: mysqlRecorded}
	var names []string
	var err error

	out := captureStdout(t, func() { names, err = r.load(context.Background(), mysqlDumpSource, f.dst, "db2") })

	require.NoError(t, err)
	assert.Equal(t, []string{"app"}, names)
	assert.Equal(t, "gzip-bytes", f.loaded)
	assert.Contains(t, out, "every recorded table (2)")
	assert.NotContains(t, out, "ow counts", "MySQL has no counts from the dump's snapshot")
	assert.Contains(t, out, "old@%")
}

func TestMySQLEventsStartOnlyAfterTheChecks(t *testing.T) {
	recorded := mysqlRecorded + consistentdump.MySQLExpiringEvent + "\tapp\tonce\n"
	for scheduler, resumed := range map[string]bool{"ON": true, "OFF": false, "DISABLED": false} {
		f := &fakeMySQL{before: mysqlFresh, after: mysqlRecorded, scheduler: scheduler}
		var err error
		out := captureStdout(t, func() {
			_, err = (&mysqlRestorer{databases: []string{"app"}, dump: mysqlTestDump, objects: recorded}).load(context.Background(), mysqlDumpSource, f.dst, "db2")
		})
		require.NoError(t, err)
		assert.Equal(t, resumed, f.resumed, scheduler)
		assert.Contains(t, out, "event app.once is not in db2")
		assert.Equal(t, !resumed, strings.Contains(out, "was already "+scheduler), "events that stay off are never silent")
		assert.Equal(t, scheduler == "OFF", strings.Contains(out, "Restart the service"), "a restart does not enable a disabled scheduler")
	}
}

func TestAMySQLDumpIsVerifiedBeforeTheTargetIsTouched(t *testing.T) {
	manifest := mysqlManifest("database\tapp", "file\t1.sql.gz\t42\t"+goodSum, "file\tobjects\t7\t"+goodSum)
	source := func(objectsSum string) podExecFunc {
		return func(_ context.Context, command []string, _ io.Reader, stdout, _ io.Writer) error {
			line := strings.Join(command, " ")
			switch {
			case strings.Contains(line, "sha256sum") && strings.Contains(line, "objects"):
				_, _ = io.WriteString(stdout, objectsSum+"  x\n")
			case strings.Contains(line, "sha256sum"):
				_, _ = io.WriteString(stdout, goodSum+"  x\n")
			case strings.Contains(line, "manifest"):
				_, _ = io.WriteString(stdout, manifest)
			default:
				_, _ = io.WriteString(stdout, mysqlRecorded)
			}
			return nil
		}
	}

	r := &mysqlRestorer{}
	require.NoError(t, r.verify(context.Background(), source(goodSum), mysqlBackupStart))
	assert.Equal(t, mysqlRestorer{databases: []string{"app"}, dump: dumpEntry{"all databases", "1.sql.gz", goodSum}, objects: mysqlRecorded}, *r)

	manifest = mysqlManifest("database\tspare", "file\t1.sql.gz\t42\t"+goodSum, "file\tobjects\t7\t"+goodSum)
	require.ErrorContains(t, (&mysqlRestorer{}).verify(context.Background(), source(goodSum), mysqlBackupStart), "name different databases")

	require.ErrorContains(t, (&mysqlRestorer{}).verify(context.Background(), source(goodSum), mysqlBackupStart.AddDate(0, 0, 1)), "copied an older one")

	err := (&mysqlRestorer{}).verify(context.Background(), source(strings.Repeat("c", 64)), mysqlBackupStart)
	assert.ErrorContains(t, err, "does not match its recorded checksum (objects)")
}

func TestAMySQLRestoreThatLacksSomethingFails(t *testing.T) {
	for _, missing := range []string{"table\tapp\tb\n", "event\tapp\tpurge\n", mysqlFresh} {
		f := &fakeMySQL{before: mysqlFresh, after: strings.Replace(mysqlRecorded, missing, "", 1), scheduler: "ON"}
		r := &mysqlRestorer{databases: []string{"app"}, dump: mysqlTestDump, objects: mysqlRecorded}

		_, err := r.load(context.Background(), mysqlDumpSource, f.dst, "db2")

		require.ErrorContains(t, err, "missing or different", missing)
		assert.False(t, f.resumed, "events must not run on an incomplete copy")
		assert.ErrorContains(t, err, "another name for the next try. Delete db2 once you have checked")
	}
}

func TestAMySQLTargetThatGainedAnEventStaysPaused(t *testing.T) {
	f := &fakeMySQL{before: mysqlFresh, after: mysqlRecorded + "event\tapp\tcleanup\n", scheduler: "ON"}

	_, err := (&mysqlRestorer{databases: []string{"app"}, dump: mysqlTestDump, objects: mysqlRecorded}).load(context.Background(), mysqlDumpSource, f.dst, "db2")

	require.ErrorContains(t, err, "does not contain, so another client wrote to it during the restore: event app cleanup")
	assert.False(t, f.resumed)
}

func TestAMySQLRestartDuringTheRestoreFailsIt(t *testing.T) {
	for _, before := range []string{"ON", "OFF"} {
		f := &fakeMySQL{before: mysqlFresh, after: mysqlRecorded, scheduler: before, restarted: true}
		var err error

		out := captureStdout(t, func() {
			_, err = (&mysqlRestorer{databases: []string{"app"}, dump: mysqlTestDump, objects: mysqlRecorded}).load(context.Background(), mysqlDumpSource, f.dst, "db2")
		})

		require.ErrorContains(t, err, "MySQL restarted, so they may have changed the restored rows", "scheduler %s before the restore", before)
		assert.NotContains(t, out, "✔")
		assert.False(t, f.resumed)
	}
}

func TestAMySQLDumpFromAnotherBackupIsRefused(t *testing.T) {
	f := &fakeMySQL{before: mysqlFresh, after: mysqlRecorded, scheduler: "ON"}

	_, err := (&mysqlRestorer{databases: []string{"app"}, dump: dumpEntry{"all databases", "1.sql.gz", goodSum}, objects: mysqlRecorded}).load(context.Background(), mysqlDumpSource, f.dst, "db2")

	require.ErrorContains(t, err, "changed while kip was reading it")
	assert.False(t, f.resumed)
}

func TestAFailedEventSwitchNamesTheServiceToRestart(t *testing.T) {
	for _, script := range []string{consistentdump.MySQLPauseEventsScript, consistentdump.MySQLResumeEventsScript} {
		f := &fakeMySQL{before: mysqlFresh, after: mysqlRecorded, scheduler: "ON"}
		dst := func(ctx context.Context, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
			if command[2] == script {
				return errors.New("stream reset by peer")
			}
			return f.dst(ctx, command, stdin, stdout, stderr)
		}
		_, err := (&mysqlRestorer{flags: " --project=shop", dump: mysqlTestDump, objects: mysqlRecorded}).load(context.Background(), mysqlDumpSource, dst, "db2")
		require.ErrorContains(t, err, "stream reset by peer")
		assert.ErrorContains(t, err, "kip service restart db2 --project=shop ")
	}
}

func TestAFailedMySQLLoadNeverClaimsARollback(t *testing.T) {
	for name, tc := range map[string]struct {
		loadErr error
		stderr  string
		want    string
	}{
		"mysql error":     {utilexec.CodeExitError{Err: errors.New("exit 1"), Code: 1}, "ERROR 1050 (42S01): Table 'a' already exists\n", "already exists"},
		"out of memory":   {utilexec.CodeExitError{Err: errors.New("exit 137"), Code: 137}, "ERROR 2013 (HY000) at line 44: Lost connection to MySQL server during query\n", "more --memory"},
		"killed silently": {utilexec.CodeExitError{Err: errors.New("exit 137"), Code: 137}, "", "more --memory"},
		"lost connection": {errors.New("stream reset by peer"), "", "connection to the target failed"},
	} {
		f := &fakeMySQL{before: mysqlFresh, scheduler: "ON", loadErr: tc.loadErr, loadStderr: tc.stderr}
		_, err := (&mysqlRestorer{dump: mysqlTestDump, objects: mysqlRecorded}).load(context.Background(), mysqlDumpSource, f.dst, "db2")
		require.ErrorContains(t, err, tc.want, name)
		assert.ErrorContains(t, err, "cannot roll back", name)
		assert.False(t, f.resumed, name)
	}
}

func TestAMySQLTargetHoldingAnythingIsRefused(t *testing.T) {
	r := &mysqlRestorer{}
	require.NoError(t, r.requireEmpty(context.Background(), (&fakeMySQL{before: mysqlFresh}).dst, "db2"))

	f := &fakeMySQL{before: mysqlFresh + "routine\tapp\tPROCEDURE p\n"}
	err := r.requireEmpty(context.Background(), f.dst, "db2")
	require.ErrorContains(t, err, "db2 already holds routine app.PROCEDURE p")
	event := &fakeMySQL{before: mysqlFresh + consistentdump.MySQLExpiringEvent + "\tapp\tpurge\n"}
	require.ErrorContains(t, r.requireEmpty(context.Background(), event.dst, "db2"), "already holds expiring event app.purge")

	_, err = r.load(context.Background(), mysqlDumpSource, f.dst, "db2")
	require.Error(t, err)
	assert.Empty(t, f.loaded, "an object created during the restore stops the load")
}

func TestAMySQLDrillPausesEventsBeforeItCountsRows(t *testing.T) {
	var ran []string
	manifest := mysqlManifest()
	exec := func(_ context.Context, command []string, _ io.Reader, stdout, _ io.Writer) error {
		var err error
		switch command[len(command)-1] {
		case consistentdump.MySQLPauseEventsScript:
			ran = append(ran, "pause")
			_, err = io.WriteString(stdout, "ON\n")
		case consistentdump.MySQLDrillScript:
			ran = append(ran, "dump")
			_, err = io.WriteString(stdout, "KIPPER_DUMP_OK\tall databases\t1\n")
		case drillDumpDir + "/manifest":
			_, err = io.WriteString(stdout, manifest)
		default:
			ran = append(ran, "count")
		}
		return err
	}
	command, script, ok := rowCountCommand("mysql")
	require.True(t, ok)

	var err error
	captureStdout(t, func() {
		err = checkServiceData(context.Background(), exec, "mysql", "db-0", command, script, mysqlBackupStart)
	})

	require.NoError(t, err)
	assert.Equal(t, []string{"pause", "count", "dump"}, ran)

	ran = nil
	captureStdout(t, func() {
		err = checkServiceData(context.Background(), exec, "mysql", "db-0", command, script, mysqlBackupStart.AddDate(0, 0, 1))
	})
	require.ErrorContains(t, err, "copied an older one")
	assert.Equal(t, []string{"pause", "count"}, ran, "an older dump must not pass the drill")
}

func TestAMySQLDrillReportsTheDump(t *testing.T) {
	run := func(result string) (string, error) {
		exec := func(_ context.Context, command []string, _ io.Reader, stdout, _ io.Writer) error {
			assert.Equal(t, consistentdump.MySQLDrillScript, command[2])
			_, err := io.WriteString(stdout, result)
			return err
		}
		var err error
		out := captureStdout(t, func() { err = checkMySQLDump(context.Background(), exec, "db-0") })
		return out, err
	}

	out, err := run("KIPPER_DUMP_OK\tall databases\t4\n")
	require.NoError(t, err)
	assert.Contains(t, out, "every recorded table (4)")

	out, err = run("KIPPER_DUMP_BAD\tall databases\tloading failed: boom\n")
	require.Error(t, err)
	assert.Contains(t, out, "loading failed: boom")

	_, err = run("KIPPER_DUMP_OK\tall databases\tnonsense\n")
	require.ErrorContains(t, err, "unexpected result")

	for _, broken := range []string{
		"",
		"\n",
		"KIPPER_DUMP_OK\tall databases\t4",
		"KIPPER_DUMP_OK\tall databases\t+4\n",
		"KIPPER_DUMP_OK\tapp\t4\n",
		"KIPPER_DUMP_SKIPPED\tall databases\t100 50\n",
		"KIPPER_DUMP_BAD\tall databases\tloading failed\nKIPPER_DUMP_NONE\n",
		"KIPPER_DUMP_NONE\nKIPPER_DUMP_BAD\tall databases\tloading failed\n",
	} {
		_, err = run(broken)
		require.Error(t, err, "output %q", broken)
	}

	killed := func(_ context.Context, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "last words")
		return utilexec.CodeExitError{Err: errors.New("exit 137"), Code: 137}
	}
	require.ErrorContains(t, checkMySQLDump(context.Background(), killed, "db-0"), "ran out of memory")
	err = checkConsistentDump(context.Background(), killed, "db-0")
	require.ErrorContains(t, err, "last words")
	var exitErr utilexec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 137, exitErr.ExitStatus())
	assert.NotContains(t, err.Error(), "memory", "Postgres keeps its own error")

	_, err = run("KIPPER_DUMP_INCOMPLETE\n")
	require.Error(t, err)

	out, err = run("KIPPER_DUMP_NONE\n")
	require.NoError(t, err)
	assert.Contains(t, out, "checked only the volume copy")
}
