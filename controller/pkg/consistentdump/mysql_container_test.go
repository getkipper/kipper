//go:build container

package consistentdump

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// server is a throwaway MySQL container. KIPPER_TEST_MYSQL_IMAGE selects the
// image, and the default is the one Kipper installs.
type server struct {
	t    *testing.T
	name string
}

var started atomic.Int64

func startMySQL(t *testing.T, options ...string) *server {
	t.Helper()
	return startMySQLWithTmpfs(t, "/run/unused", options...)
}

// startMySQLWithTmpfs also mounts a tmpfs, given as path and options. The
// remaining options go to mysqld.
func startMySQLWithTmpfs(t *testing.T, tmpfs string, options ...string) *server {
	t.Helper()
	image := os.Getenv("KIPPER_TEST_MYSQL_IMAGE")
	if image == "" {
		image = "mysql:8-oracle"
	}
	s := &server{t: t, name: fmt.Sprintf("kipper-dump-test-%d-%d", os.Getpid(), started.Add(1))}
	run := []string{"run", "-d", "--rm", "--name", s.name, "-e", "MYSQL_ROOT_PASSWORD=scratch", "-e", "MYSQL_DATABASE=app", "--tmpfs", "/var/lib/mysql", "--tmpfs", tmpfs, "--memory", "1500m", "--memory-swap", "1500m", image}
	out, err := exec.Command("docker", append(run, options...)...).CombinedOutput() //nolint:gosec // The test starts its own container.
	require.NoError(t, err, string(out))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-fv", s.name).Run() }) //nolint:gosec // The name is generated above.
	require.Eventually(t, func() bool {
		_, err := s.try(nil, "mysqladmin", "ping", "-h", "127.0.0.1", "--protocol=tcp", "-uroot", "-pscratch")
		return err == nil
	}, 2*time.Minute, time.Second)
	return s
}

func (s *server) try(stdin []byte, command ...string) (string, error) {
	cmd := exec.Command("docker", append([]string{"exec", "-i", s.name}, command...)...) //nolint:gosec // The test runs fixed commands in its own container.
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("%w: %s", err, stderr.String())
	}
	return stdout.String(), err
}

func (s *server) sql(statement string) string {
	s.t.Helper()
	out, err := s.try([]byte(statement), "sh", "-c", `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot -N -B --default-character-set=utf8mb4`)
	require.NoError(s.t, err)
	return strings.TrimSpace(out)
}

// drill pauses events before running the script to match kip's restore checks.
func (s *server) drill(script string) (string, error) {
	s.t.Helper()
	_, err := s.try(nil, "sh", "-c", MySQLPauseEventsScript)
	require.NoError(s.t, err)
	return s.try(nil, "sh", "-c", script)
}

func (s *server) dump() (string, error) {
	s.t.Helper()
	_, _ = s.try(nil, "mkdir", "-p", MountPath)
	_, err := s.try(nil, "sh", "-c", MySQLDumpScript)
	manifest, readErr := s.try(nil, "cat", CurrentDir+"/manifest")
	require.NoError(s.t, readErr)
	return manifest, err
}

func (s *server) file(name string) []byte {
	s.t.Helper()
	out, err := s.try(nil, "cat", CurrentDir+"/"+name)
	require.NoError(s.t, err)
	return []byte(out)
}

const sampleData = "CREATE DATABASE `-x$(id) &``;`; CREATE TABLE `-x$(id) &``;`.`t``$(id)`(id INT);" +
	"CREATE DATABASE shop; CREATE DATABASE `odd-name`; CREATE DATABASE `with space`; CREATE DATABASE aaa;" +
	"CREATE TABLE shop.a(id INT AUTO_INCREMENT PRIMARY KEY, v VARCHAR(40), n INT, twice INT GENERATED ALWAYS AS (n * 2) STORED);" +
	"CREATE TABLE `odd-name`.b(id INT AUTO_INCREMENT PRIMARY KEY, v VARCHAR(40));" +
	"CREATE TABLE `odd-name`.child(a INT, FOREIGN KEY (a) REFERENCES shop.a(id));" +
	"ALTER DATABASE app CHARACTER SET latin1 COLLATE latin1_german2_ci;" +
	"CREATE TABLE app.big(b LONGBLOB); INSERT INTO app.big VALUES (REPEAT('z', 40000000));" +
	"CREATE TABLE `with space`.`we|ird tab`(e VARCHAR(20) CHARACTER SET utf8mb4, b VARBINARY(20));" +
	"INSERT INTO shop.a(v, n) VALUES ('one', 1), ('two', 2); INSERT INTO `odd-name`.b(v) VALUES ('one'), ('two'); INSERT INTO `odd-name`.child VALUES (1);" +
	"INSERT INTO `with space`.`we|ird tab` VALUES ('😀', x'00ff0a0d1a27');" +
	"CREATE VIEW aaa.v AS SELECT * FROM shop.a;" +
	"CREATE TRIGGER shop.t BEFORE INSERT ON shop.a FOR EACH ROW SET NEW.v = CONCAT(NEW.v, '!');" +
	"CREATE PROCEDURE shop.p() SELECT 1; CREATE EVENT shop.once ON SCHEDULE AT '2099-01-01' DO SET @x = 1; CREATE EVENT shop.e ON SCHEDULE EVERY 1 YEAR STARTS '2099-01-01' DO SET @x = 1;"

func (s *server) fingerprint() string {
	return s.sql("SELECT id, v, n, twice FROM shop.a ORDER BY id; SELECT * FROM `odd-name`.b ORDER BY id;" +
		"SELECT HEX(e), HEX(b) FROM `with space`.`we|ird tab`; SELECT COUNT(*) FROM aaa.v; SELECT SHA1(b) FROM app.big;" +
		"SELECT default_collation_name FROM information_schema.schemata WHERE schema_name = 'app';")
}

func TestMySQLDumpDrillAndRestore(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql(sampleData)
	want := source.fingerprint()

	manifest, err := source.dump()
	require.NoError(t, err, manifest)
	assert.True(t, strings.HasPrefix(manifest, "format\t"+MySQLFormat+"\n"))
	assert.True(t, strings.HasSuffix(manifest, "complete\ttrue\n"))
	for _, db := range []string{"-x$(id) &`;", "aaa", "app", "odd-name", "shop", "with space"} {
		assert.Contains(t, manifest, "database\t"+db+"\n")
	}

	target := startMySQL(t)
	packet := target.sql("SELECT @@GLOBAL.max_allowed_packet")
	fresh, err := target.try(nil, "sh", "-c", MySQLObjectsScript)
	require.NoError(t, err)
	assert.Regexp(t, `^database\tapp\t[^\n]+\n$`, fresh, "a new service has only its empty database")
	_, err = target.try(source.file(MySQLDumpFile), "sh", "-c", MySQLLoadScript)
	require.NoError(t, err)
	assert.Equal(t, want, target.fingerprint())
	objects, err := target.try(nil, "sh", "-c", MySQLObjectsScript)
	require.NoError(t, err)
	assert.Equal(t, string(source.file("objects")), objects)
	assert.Contains(t, objects, "routine\tshop\tPROCEDURE p\n")
	assert.Contains(t, objects, "trigger\tshop\tt\n")
	assert.Contains(t, objects, "event\tshop\te\n")
	assert.Contains(t, objects, MySQLExpiringEvent+"\tshop\tonce\n")
	assert.Equal(t, packet, target.sql("SELECT @@GLOBAL.max_allowed_packet"))

	source.sql("DELETE FROM shop.a WHERE id = 2; DROP DATABASE aaa")
	out, err := source.drill(MySQLDrillScript)
	require.NoError(t, err)
	assert.Equal(t, "KIPPER_DUMP_OK\tall databases\t6\n", out)
	assert.Equal(t, want, source.fingerprint(), "the drill loads the dump, so later changes in the copy are gone")

	source.sql("SET GLOBAL event_scheduler = ON")
	out, err = source.try(nil, "sh", "-c", MySQLDrillScript)
	require.NoError(t, err)
	assert.Contains(t, out, "KIPPER_DUMP_BAD\tall databases\tscheduled events were not paused")
	assert.NotContains(t, out, "KIPPER_DUMP_OK")
}

func TestMySQLDumpIsOneSnapshotAcrossDatabases(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql(sampleData)
	source.sql("INSERT INTO shop.a(v, n) SELECT 'fill', 1 FROM information_schema.columns c1, information_schema.columns c2 LIMIT 150000;" +
		"DELETE FROM `odd-name`.b; INSERT INTO `odd-name`.b(v) SELECT v FROM shop.a;")
	writer := "rm -f /tmp/stop; (export MYSQL_PWD=scratch; n=0; while [ ! -f /tmp/stop ] && [ $n -lt 5000 ]; do n=$((n+1)); " +
		"mysql -uroot -e 'START TRANSACTION; INSERT INTO shop.a(v, n) VALUES (\"w\", 1); INSERT INTO `odd-name`.b(v) VALUES (\"w\"); COMMIT'; done) >/dev/null 2>&1 &"
	_, err := source.try(nil, "sh", "-c", writer)
	require.NoError(t, err)
	const filled = 150002
	rows := func(s *server) int {
		n, err := strconv.Atoi(s.sql("SELECT COUNT(*) FROM shop.a"))
		require.NoError(t, err)
		return n
	}
	require.Eventually(t, func() bool { return rows(source) > filled }, 20*time.Second, 200*time.Millisecond, "the writer must be running before the dump")

	// Force a commit during the dump so separate snapshots could yield different counts.
	source.replaceTool("gzip", `count() { mysql -uroot -N -B -e "SELECT COUNT(*) FROM shop.a"; }
{ head -c 1000000; n=$(count); until [ "$(count)" -gt "$n" ]; do sleep 0.1; done; cat; } | gzip.real "$@"`)
	manifest, err := source.dump()
	afterDump := rows(source)
	_, _ = source.try(nil, "touch", "/tmp/stop")
	require.NoError(t, err, manifest)

	target := startMySQL(t)
	_, err = target.try(source.file(MySQLDumpFile), "sh", "-c", MySQLLoadScript)
	require.NoError(t, err)
	dumped := rows(target)
	assert.Equal(t, strconv.Itoa(dumped), target.sql("SELECT COUNT(*) FROM `odd-name`.b"))
	assert.Greater(t, dumped, filled, "commits before the snapshot")
	assert.Less(t, dumped, afterDump, "commits while the dump ran")
}

func TestMySQLDumpAndTargetCheckLeaveOutSystemSchemas(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql("CREATE TABLE app.a(id INT); CREATE TABLE mysql.from_source(id INT) ENGINE=MyISAM")
	manifest, err := source.dump()
	require.NoError(t, err, manifest)
	assert.NotContains(t, manifest+string(source.file("objects")), "from_source")

	target := startMySQL(t)
	target.sql("CREATE TABLE mysql.kept(id INT); INSERT INTO mysql.kept VALUES (7)")
	before, err := target.try(nil, "sh", "-c", MySQLObjectsScript)
	require.NoError(t, err)
	assert.NotContains(t, before, "kept")
	_, err = target.try(source.file(MySQLDumpFile), "sh", "-c", MySQLLoadScript)
	require.NoError(t, err)
	after, err := target.try(nil, "sh", "-c", MySQLObjectsScript)
	require.NoError(t, err)
	assert.Equal(t, string(source.file("objects")), after)
	assert.Equal(t, "7", target.sql("SELECT id FROM mysql.kept"))
	assert.Equal(t, "0", target.sql("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'mysql' AND table_name = 'from_source'"))
}

func TestMySQLDumpNamesTablesOutsideInnoDB(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql("CREATE TABLE app.old(id INT) ENGINE=MyISAM; CREATE TABLE app.fine(id INT)")

	manifest, err := source.dump()

	assert.Error(t, err)
	assert.Contains(t, manifest, "complete\tfalse")
	assert.Contains(t, manifest, "app.old (MyISAM)")
}

func TestMySQLDumpFailsWhenTheSchemaChangesMeanwhile(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql("CREATE TABLE app.a(id INT)")
	source.replaceTool("mysqldump", `mysqldump.real "$@" || exit $?
mysql -uroot -e "ALTER TABLE app.a ADD INDEX (id)"`)
	source.sql("DO SLEEP(1.1)")

	manifest, err := source.dump()

	assert.Error(t, err)
	assert.Contains(t, manifest, "tables or other objects changed during the dump")
}

func TestMySQLDumpFailsWhenATableChangesAfterTheSnapshot(t *testing.T) {
	for name, change := range map[string]string{
		"truncate": "TRUNCATE app.zz", "add column": "ALTER TABLE app.zz ADD COLUMN c INT", "drop": "DROP TABLE app.zz",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			source := startMySQL(t)
			source.sql("CREATE TABLE app.aa(v BLOB); CREATE TABLE app.zz(id INT); INSERT INTO app.zz VALUES (1);" +
				"SET cte_max_recursion_depth = 60000; INSERT INTO app.aa WITH RECURSIVE n AS (SELECT 1 i UNION ALL SELECT i + 1 FROM n WHERE i < 60000) SELECT REPEAT('x', 2000) FROM n;")
			// Pause while dumping app.aa so app.zz changes after the snapshot but before mysqldump reads it.
			source.replaceTool("gzip", `{ head -c 20000000; mysql -uroot -e "`+change+`"; cat; } | gzip.real "$@"`)

			manifest, err := source.dump()

			assert.Error(t, err)
			assert.Contains(t, manifest, "complete\tfalse")
			assert.Contains(t, manifest, "mysqldump failed")
		})
	}
}

func TestMySQLDumpFailures(t *testing.T) {
	t.Parallel()
	source := startMySQLWithTmpfs(t, MountPath+":size=70m")
	source.sql("CREATE TABLE app.a(id INT AUTO_INCREMENT PRIMARY KEY, v BLOB); SET cte_max_recursion_depth = 200000;" +
		"INSERT INTO app.a(v) WITH RECURSIVE n AS (SELECT 1 i UNION ALL SELECT i + 1 FROM n WHERE i < 100000) SELECT RANDOM_BYTES(900) FROM n;")

	manifest, err := source.dump()
	assert.Error(t, err)
	assert.Contains(t, manifest, "KiB free", "the check comes before the dump")

	_, err = source.try(nil, "sh", "-c", strings.Replace(MySQLDumpScript, `[ "$free" -gt`, `true || [ "$free" -gt`, 1))
	assert.Error(t, err, "a volume that fills up during the dump")

	_, err = source.try(nil, "sh", "-c", "MYSQL_ROOT_PASSWORD=wrong; "+MySQLDumpScript)
	assert.Error(t, err)
}

func TestMySQLLoadAndDrillRefuseADamagedDump(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql(sampleData)
	_, err := source.dump()
	require.NoError(t, err)
	file := source.file(MySQLDumpFile)

	target := startMySQL(t)
	_, err = target.try(file[:len(file)/2], "sh", "-c", MySQLLoadScript)
	assert.Error(t, err, "a truncated stream")

	_, err = source.try(nil, "sh", "-c", "printf x >> "+CurrentDir+"/"+MySQLDumpFile)
	require.NoError(t, err)
	out, err := source.drill(MySQLDrillScript)
	require.NoError(t, err)
	assert.Contains(t, out, "KIPPER_DUMP_BAD\tall databases\t1.sql.gz does not match its recorded checksum")
	assert.Equal(t, "2", source.sql("SELECT COUNT(*) FROM shop.a"), "a damaged dump must not drop the copy")
}

func TestMySQLMissingDefiners(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql("CREATE USER 'old app'@'%' IDENTIFIED BY 'x'; CREATE TABLE app.a(id INT);" +
		"CREATE DEFINER='old app'@'%' SQL SECURITY DEFINER VIEW app.v AS SELECT 1 one; CREATE DEFINER='old app'@'%' PROCEDURE app.p() SELECT 1;")
	out, err := source.try(nil, "sh", "-c", MySQLMissingDefinersScript)
	require.NoError(t, err)
	assert.Empty(t, out)

	source.sql("DROP USER 'old app'@'%'")
	out, err = source.try(nil, "sh", "-c", MySQLMissingDefinersScript)
	require.NoError(t, err)
	assert.Equal(t, "old app@%\n", out)

	source.sql("CREATE USER 'Old App'@'%' IDENTIFIED BY 'x'")
	out, err = source.try(nil, "sh", "-c", MySQLMissingDefinersScript)
	require.NoError(t, err)
	assert.Equal(t, "old app@%\n", out, "a user whose name differs in case is another user")
}

func TestMySQLPauseNeedsToSeeRunningEvents(t *testing.T) {
	t.Parallel()
	for _, options := range [][]string{{"--performance-schema=OFF"}, {"--performance-schema-max-thread-instances=1"}} {
		t.Run(options[0], func(t *testing.T) {
			_, err := startMySQL(t, options...).try(nil, "sh", "-c", MySQLPauseEventsScript)
			assert.ErrorContains(t, err, "the Performance Schema is off or incomplete")
		})
	}
	t.Run("scheduler disabled at startup", func(t *testing.T) {
		was, err := startMySQL(t, "--performance-schema=OFF", "--event-scheduler=DISABLED").try(nil, "sh", "-c", MySQLPauseEventsScript)
		require.NoError(t, err)
		assert.Equal(t, "DISABLED\n", was)
	})
}

func TestMySQLPauseWaitsForARunningEvent(t *testing.T) {
	t.Parallel()
	server := startMySQL(t)
	runEvent := func(name string, seconds int) {
		server.sql(fmt.Sprintf("USE app; CREATE TABLE IF NOT EXISTS ticks(id INT);\nDELIMITER //\n"+
			"CREATE EVENT %s ON SCHEDULE AT CURRENT_TIMESTAMP DO BEGIN DO SLEEP(%d); INSERT INTO app.ticks VALUES (1); END//\n", name, seconds))
		require.Eventually(t, func() bool {
			return server.sql("SELECT COUNT(*) FROM performance_schema.threads WHERE name = 'thread/sql/event_worker'") == "1"
		}, 10*time.Second, 100*time.Millisecond)
	}

	runEvent("short", 4)
	was, err := server.try(nil, "sh", "-c", MySQLPauseEventsScript)
	require.NoError(t, err)
	assert.Equal(t, "ON\n", was)
	assert.Equal(t, "1", server.sql("SELECT COUNT(*) FROM app.ticks"), "the event has finished")

	server.sql("SET GLOBAL event_scheduler = ON")
	runEvent("endless", 600)
	impatient := strings.Replace(MySQLPauseEventsScript, "-lt 60", "-lt 2", 1)
	require.NotEqual(t, MySQLPauseEventsScript, impatient)
	_, err = server.try(nil, "sh", "-c", impatient)
	assert.ErrorContains(t, err, "a scheduled event is still running")
}

func TestMySQLLoadKeepsATableThatAppearedMeanwhile(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql("CREATE TABLE app.a(id INT); INSERT INTO app.a VALUES (1)")
	_, err := source.dump()
	require.NoError(t, err)

	source.sql("DELETE FROM app.a; INSERT INTO app.a VALUES (7)")
	_, err = source.try(source.file(MySQLDumpFile), "sh", "-c", MySQLLoadScript)

	assert.ErrorContains(t, err, "already exists")
	assert.Equal(t, "7", source.sql("SELECT id FROM app.a"))
}

func gzipped(t *testing.T, sql string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, err := w.Write([]byte(sql))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return b.Bytes()
}

func TestMySQLEventsStayPausedUntilResumed(t *testing.T) {
	t.Parallel()
	target := startMySQL(t)
	was, err := target.try(nil, "sh", "-c", MySQLPauseEventsScript)
	require.NoError(t, err)
	assert.Equal(t, "ON\n", was)

	_, err = target.try(gzipped(t, "USE app; CREATE TABLE ticks(id INT); CREATE EVENT tick ON SCHEDULE EVERY 1 SECOND DO INSERT INTO app.ticks VALUES (1);"+
		"DO SLEEP(3);"), "sh", "-c", MySQLLoadScript)

	require.NoError(t, err)
	assert.Equal(t, "0", target.sql("SELECT COUNT(*) FROM app.ticks"))
	now, err := target.try(nil, "sh", "-c", MySQLEventSchedulerScript)
	require.NoError(t, err)
	assert.Equal(t, "OFF\n", now)
	_, err = target.try(nil, "sh", "-c", MySQLResumeEventsScript)
	require.NoError(t, err)
	now, err = target.try(nil, "sh", "-c", MySQLEventSchedulerScript)
	require.NoError(t, err)
	assert.Equal(t, "ON\n", now, "a restarted server reports its default the same way")
	assert.Eventually(t, func() bool { return target.sql("SELECT COUNT(*) > 0 FROM app.ticks") == "1" }, 20*time.Second, time.Second)
}

// replaceTool puts a wrapper in front of a program in the container. The
// original stays available as <name>.real.
func (s *server) replaceTool(name, script string) {
	s.t.Helper()
	_, err := s.try([]byte("#!/bin/sh\n"+script+"\n"), "sh", "-c", "p=$(command -v "+name+") && mv $p $p.real && cat > $p && chmod 755 $p")
	require.NoError(s.t, err)
}

func TestMySQLDumpFailsWhenADatabaseAppearsMeanwhile(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.replaceTool("awk", `awk.real "$@" || exit $?
case "$*" in *InnoDB*) mysql -uroot -e "CREATE DATABASE late; CREATE TABLE late.t(id INT); INSERT INTO late.t VALUES (1)";; esac`)

	manifest, err := source.dump()

	assert.Error(t, err)
	assert.Contains(t, manifest, "tables or other objects changed during the dump")
}

func TestMySQLDumpNoticesAChangedView(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql("CREATE VIEW app.v AS SELECT 1 AS n")
	source.replaceTool("mysqldump", `mysqldump.real "$@" || exit $?
mysql -uroot -e "CREATE OR REPLACE VIEW app.v AS SELECT 2 AS n"`)

	manifest, err := source.dump()

	assert.Error(t, err)
	assert.Contains(t, manifest, "tables or other objects changed during the dump")
}

func TestMySQLDumpNeedsTheWholeDatabaseList(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql("CREATE DATABASE shop")
	short := strings.Replace(MySQLDumpScript, `done < "$D/databases"`, `done <<X
$(head -n 1 "$D/databases")
X`, 1)
	require.NotEqual(t, MySQLDumpScript, short)

	_, _ = source.try(nil, "mkdir", "-p", MountPath)
	_, err := source.try(nil, "sh", "-c", short)

	assert.ErrorContains(t, err, "reading the list of databases failed")
}

func TestMySQLObjectsKeepAPreservedEvent(t *testing.T) {
	t.Parallel()
	source, target := startMySQL(t), startMySQL(t)
	source.sql("CREATE EVENT app.kept ON SCHEDULE AT CURRENT_TIMESTAMP ON COMPLETION PRESERVE DO DO 1")
	require.Eventually(t, func() bool {
		return source.sql("SELECT status FROM information_schema.events WHERE event_name = 'kept'") == "DISABLED"
	}, 10*time.Second, 200*time.Millisecond)
	_, err := source.dump()
	require.NoError(t, err)

	_, err = target.try(source.file(MySQLDumpFile), "sh", "-c", MySQLLoadScript)
	require.NoError(t, err)
	objects, err := target.try(nil, "sh", "-c", MySQLObjectsScript)

	require.NoError(t, err)
	assert.Contains(t, objects, "event\tapp\tkept\n")
	assert.NotContains(t, objects, MySQLExpiringEvent)
}

func TestMySQLDumpNeedsItsSQLMode(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.replaceTool("mysqldump", `mysqldump.real "$@" | grep -v "SQL_MODE='NO_AUTO"`)

	manifest, err := source.dump()

	assert.Error(t, err)
	assert.Contains(t, manifest, "no SQL mode line that can be changed")
}

func TestMySQLDumpKeepsUnusualValues(t *testing.T) {
	t.Parallel()
	source, target := startMySQL(t), startMySQL(t)
	source.sql("SET sql_mode = 'ALLOW_INVALID_DATES,NO_AUTO_VALUE_ON_ZERO';" +
		"CREATE TABLE app.a(id INT AUTO_INCREMENT PRIMARY KEY, d DATE, state ENUM('new', 'paid'));" +
		"INSERT INTO app.a VALUES (0, '2004-04-31', 'new'), (1, '0000-00-00', 'unknown'), (2, '2004-00-10', 'paid')")
	const rows = "SELECT id, CAST(d AS CHAR), state + 0 FROM app.a ORDER BY id"
	want := source.sql(rows)
	require.Contains(t, want, "2004-04-31")
	require.Contains(t, want, "0000-00-00\t0", "an unknown ENUM value is stored with index 0")
	_, err := source.dump()
	require.NoError(t, err)

	_, err = target.try(source.file(MySQLDumpFile), "sh", "-c", MySQLLoadScript)

	require.NoError(t, err)
	assert.Equal(t, want, target.sql(rows))
}

func TestMySQLDumpRefusesNamesThatMysqldumpEscapes(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	for _, name := range []string{`single'quote`, `double"quote`, `back\slash`} {
		source.sql("CREATE DATABASE `" + name + "`")

		manifest, err := source.dump()

		assert.Error(t, err, name)
		assert.Contains(t, manifest, "a database name contains a quotation mark, backslash", name)
		source.sql("DROP DATABASE `" + name + "`")
	}
}

func TestMySQLDumpNeedsItsManifestHeader(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	broken := strings.Replace(MySQLDumpScript, "printf 'format", "false 'format", 1)
	require.NotEqual(t, MySQLDumpScript, broken)

	_, _ = source.try(nil, "mkdir", "-p", MountPath)
	_, err := source.try(nil, "sh", "-c", broken)
	require.Error(t, err)

	manifest, _ := source.try(nil, "cat", CurrentDir+"/manifest")
	assert.NotContains(t, manifest, "complete\ttrue")
}

func TestMySQLDrillFailsIfTheComparisonCannotBeRead(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql("CREATE TABLE app.a(id INT)")
	_, err := source.dump()
	require.NoError(t, err)
	broken := strings.Replace(MySQLDrillScript, `print }' "$W/diff"`, `print }' "$W/gone"`, 1)
	require.NotEqual(t, MySQLDrillScript, broken)

	out, err := source.drill(broken)

	require.NoError(t, err)
	assert.Contains(t, out, "KIPPER_DUMP_BAD\tall databases\tcomparing the restored tables failed")
	assert.NotContains(t, out, "KIPPER_DUMP_OK")
}

func TestMySQLDumpNeedsItsDatabaseDefaults(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	broken := strings.Replace(MySQLDumpScript, `cat "$D/defaults"`, `false`, 1)
	require.NotEqual(t, MySQLDumpScript, broken)

	_, _ = source.try(nil, "mkdir", "-p", MountPath)
	_, err := source.try(nil, "sh", "-c", broken)

	assert.ErrorContains(t, err, "mysqldump failed")
}

func TestMySQLDumpNamesABrokenView(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql("CREATE TABLE app.a(id INT); CREATE VIEW app.v AS SELECT id FROM app.a; DROP TABLE app.a")

	manifest, err := source.dump()

	assert.Error(t, err)
	assert.Contains(t, manifest, "complete\tfalse")
	assert.Contains(t, manifest, "app.v")
}

func TestMySQLObjectsUseOneNameForUTF8MB3(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql("CREATE DATABASE old CHARACTER SET utf8mb3 COLLATE utf8mb3_bin")

	objects, err := source.try(nil, "sh", "-c", MySQLObjectsScript)

	require.NoError(t, err)
	assert.Contains(t, objects, "database\told\tutf8 utf8_bin\n")
}

func TestMySQLDrillNeedsTheWholeDumpAndItsRecord(t *testing.T) {
	t.Parallel()
	source := startMySQL(t)
	source.sql("CREATE TABLE app.a(id INT); INSERT INTO app.a VALUES (1), (2)")
	_, err := source.dump()
	require.NoError(t, err)

	_, err = source.try(nil, "sh", "-c", "cp "+CurrentDir+"/objects /tmp/objects && : > "+CurrentDir+"/objects")
	require.NoError(t, err)
	out, err := source.drill(MySQLDrillScript)
	require.NoError(t, err)
	assert.Contains(t, out, "KIPPER_DUMP_BAD\tall databases\tobjects does not match")
	assert.Equal(t, "2", source.sql("SELECT COUNT(*) FROM app.a"), "nothing is dropped without a valid record")

	_, err = source.try(nil, "sh", "-c", "cp /tmp/objects "+CurrentDir+"/objects")
	require.NoError(t, err)
	_, err = source.try(nil, "sh", "-c", "cp "+CurrentDir+"/manifest /tmp/manifest && sed -i 's/^database.*app$/database\tspare/' "+CurrentDir+"/manifest")
	require.NoError(t, err)
	source.sql("CREATE DATABASE spare; CREATE TABLE spare.t(id INT)")
	out, err = source.drill(MySQLDrillScript)
	require.NoError(t, err)
	assert.Contains(t, out, "name different databases")
	assert.Equal(t, "0", source.sql("SELECT COUNT(*) FROM spare.t"), "a database that is not in the dump is never dropped")
	_, err = source.try(nil, "sh", "-c", "cp /tmp/manifest "+CurrentDir+"/manifest")
	require.NoError(t, err)

	source.replaceTool("gzip", `gzip.real "$@" | sed '/^INSERT/d'; exit 1`)
	out, err = source.drill(MySQLDrillScript)
	require.NoError(t, err)
	assert.Contains(t, out, "KIPPER_DUMP_BAD\tall databases\tloading failed", "a decompressor that stops early without a message")
}
