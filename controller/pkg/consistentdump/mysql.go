package consistentdump

const (
	// MySQLFormat identifies the dump format on the first line of the manifest.
	MySQLFormat = "kipper-dump-mysql/1"
	// MySQLDumpFile holds all user databases as gzipped SQL.
	MySQLDumpFile = "1.sql.gz"
	// MySQLObjectsFile records database defaults, tables, views, routines,
	// triggers, and events for comparison after a restore.
	MySQLObjectsFile = "objects"
	// MySQLExpiringEvent marks one-time or finite recurring events without
	// ON COMPLETION PRESERVE. MySQL can drop them on load if they have expired.
	MySQLExpiringEvent = "expiring event"

	mysqlSystemSchemas = `('mysql', 'sys', 'performance_schema', 'information_schema')`
	mysqlQuery         = `mysql -uroot -N -B --default-character-set=utf8mb4`
	mysqlPassword      = "export MYSQL_PWD=\"${MYSQL_ROOT_PASSWORD:-}\"\n" //nolint:gosec // The shell reads the password from the container environment at runtime.
	mysqlObjects       = `SELECT 'database' AS kind, schema_name AS db, REPLACE(CONCAT(default_character_set_name, ' ', default_collation_name), 'utf8mb3', 'utf8') AS name, '' AS engine, NULL AS changed
  FROM information_schema.schemata WHERE schema_name NOT IN ` + mysqlSystemSchemas + `
UNION ALL SELECT 'table', table_schema, table_name, COALESCE(engine, ''), create_time
  FROM information_schema.tables WHERE table_type = 'BASE TABLE' AND table_schema NOT IN ` + mysqlSystemSchemas + `
UNION ALL SELECT 'view', table_schema, table_name, '', MD5(CONCAT_WS('|', view_definition, definer, security_type, check_option))
  FROM information_schema.views WHERE table_schema NOT IN ` + mysqlSystemSchemas + `
UNION ALL SELECT 'routine', routine_schema, CONCAT(routine_type, ' ', routine_name), '', last_altered
  FROM information_schema.routines WHERE routine_schema NOT IN ` + mysqlSystemSchemas + `
UNION ALL SELECT 'trigger', trigger_schema, trigger_name, '', created
  FROM information_schema.triggers WHERE trigger_schema NOT IN ` + mysqlSystemSchemas + `
UNION ALL SELECT IF(on_completion = 'PRESERVE' OR (event_type = 'RECURRING' AND ends IS NULL), 'event', '` + MySQLExpiringEvent + `'), event_schema, event_name, '', last_altered
  FROM information_schema.events WHERE event_schema NOT IN ` + mysqlSystemSchemas

	// Hex encoding can double a row's size. Raise both packet limits to 1 GiB
	// before connecting so the load session inherits the server's new limit.
	mysqlLoad        = `mysql -uroot --default-character-set=utf8mb4 --max-allowed-packet=1G --init-command="SET SESSION sql_log_bin = 0"`
	mysqlRaisePacket = `packet=$(mysql -uroot -N -B -e "SELECT @@GLOBAL.max_allowed_packet") && mysql -uroot -e "SET GLOBAL max_allowed_packet = 1073741824"`
	mysqlResetPacket = `mysql -uroot -e "SET GLOBAL max_allowed_packet = $packet"`
)

// MySQLObjectsScript prints tab-separated rows in byte order. Each row gives
// the object kind, database, and name. Database rows use "database", the name,
// and the default character set and collation. The script maps utf8mb3 to utf8
// so defaults compare equally across the MySQL 8.0 releases that renamed it.
const MySQLObjectsScript = mysqlPassword + `list=$(` + mysqlQuery + ` <<'SQL'
SELECT kind, db, name FROM (` + mysqlObjects + `) AS objects;
SQL
) || exit 1
[ -z "$list" ] || printf '%s\n' "$list" | LC_ALL=C sort
`

// MySQLMissingDefinersScript lists missing accounts that views, routines,
// triggers, or events run as. MySQL can load these objects but refuses to run
// them without their definers. The query matches usernames case-sensitively
// and ignores case in hostnames. It prints each missing account once, in order.
const MySQLMissingDefinersScript = mysqlPassword + mysqlQuery + ` <<'SQL'
SELECT DISTINCT account FROM (SELECT CONVERT(definer USING utf8mb4) COLLATE utf8mb4_bin AS account FROM (
  SELECT definer FROM information_schema.views WHERE security_type = 'DEFINER' AND table_schema NOT IN ` + mysqlSystemSchemas + `
  UNION ALL SELECT definer FROM information_schema.routines WHERE security_type = 'DEFINER' AND routine_schema NOT IN ` + mysqlSystemSchemas + `
  UNION ALL SELECT definer FROM information_schema.triggers WHERE trigger_schema NOT IN ` + mysqlSystemSchemas + `
  UNION ALL SELECT definer FROM information_schema.events WHERE event_schema NOT IN ` + mysqlSystemSchemas + `
) AS definers) AS accounts WHERE NOT EXISTS (
  SELECT 1 FROM mysql.user u WHERE CONVERT(CONCAT(u.user, '@', LOWER(u.host)) USING utf8mb4) COLLATE utf8mb4_bin =
    CONCAT(LEFT(account, CHAR_LENGTH(account) - CHAR_LENGTH(SUBSTRING_INDEX(account, '@', -1))), LOWER(SUBSTRING_INDEX(account, '@', -1)))
) ORDER BY 1;
SQL
`

// MySQLPauseEventsScript pauses the scheduler so events cannot run against
// partially restored data. On success it prints the previous setting (ON, OFF,
// or DISABLED). MySQL fixes DISABLED at startup, so the script skips the wait.
//
// Pausing lets active events finish. The script leaves the scheduler paused
// and fails if Performance Schema cannot reliably report running events or
// if workers are still active after 60 one-second waits.
const MySQLPauseEventsScript = mysqlPassword + `was=$(mysql -uroot -N -B -e "SELECT @@GLOBAL.event_scheduler") || exit 1
[ "$was" != ON ] || mysql -uroot -e "SET GLOBAL event_scheduler = OFF" || exit 1
[ "$was" != DISABLED ] || { echo DISABLED; exit 0; }
[ "$(mysql -uroot -N -B -e "SELECT @@performance_schema AND variable_value = 0 FROM performance_schema.global_status WHERE variable_name = 'Performance_schema_thread_instances_lost'")" = 1 ] ||
  { echo "the Performance Schema is off or incomplete, so kip cannot see whether a scheduled event is still running" >&2; exit 1; }
waited=0
while running=$(mysql -uroot -N -B -e "SELECT COUNT(*) FROM performance_schema.threads WHERE name = 'thread/sql/event_worker'") || exit 1; [ "$running" != 0 ]; do
  [ "$waited" -lt 60 ] || { echo "a scheduled event is still running after a minute" >&2; exit 1; }
  sleep 1; waited=$((waited + 1))
done
printf '%s\n' "$was"
`

// MySQLEventSchedulerScript prints ON, OFF, or DISABLED for the event
// scheduler. A server restart resets it to the configured value.
const MySQLEventSchedulerScript = mysqlPassword + `mysql -uroot -N -B -e "SELECT @@GLOBAL.event_scheduler"
`

// MySQLResumeEventsScript turns the scheduler on. Call it only if the pause
// script returned ON and all restore checks passed.
const MySQLResumeEventsScript = mysqlPassword + `mysql -uroot -e "SET GLOBAL event_scheduler = ON"
`

// MySQLLoadScript reads gzipped SQL from stdin and skips binary logging to
// avoid writing the data twice. It temporarily raises the server packet limit
// and reports decompression, load, or reset failures. MySQL commits as it goes,
// so a failed load can leave partial data. The dump omits DROP TABLE so a
// conflicting table stops the load and keeps its rows.
const MySQLLoadScript = mysqlPassword + `rc=$(mktemp) || exit 1
trap 'rm -f "$rc"' EXIT
` + mysqlRaisePacket + ` || exit 1
{ gzip -dc; echo $? > "$rc"; } | ` + mysqlLoad + `
load=$?
` + mysqlResetPacket + `
reset=$?
[ "$load" = 0 ] || exit "$load"
[ "$(cat "$rc")" = 0 ] || { echo "the dump could not be decompressed completely" >&2; exit 1; }
[ "$reset" = 0 ] || { echo "the dump is loaded, but resetting max_allowed_packet failed" >&2; exit 1; }
`

// MySQLDumpScript replaces the previous dump in CurrentDir before Velero
// copies the volumes. A single mysqldump captures all user databases in one
// InnoDB snapshot so cross-database views load after their tables. Failures exit
// with status 1 so Velero counts the failed hook.
//
// Other engines fall outside the snapshot, and schema changes can silently
// invalidate it. The hook rejects non-InnoDB tables and compares inventories
// before and after reading the database list, defaults, and data. This catches
// changes such as a new database without taking an instance-wide backup lock
// that would block migrations. ALTER TABLE can still wait for a table being
// dumped. Changes reversed between checks can escape detection.
// The manifest cannot represent tabs or line breaks in database
// names, and mysqldump misquotes names containing quotes or backslashes.
//
// ALLOW_INVALID_DATES keeps stored dates such as 2004-04-31 from becoming
// zero dates on load. Leaving strict mode off lets MySQL reload stored ENUM
// values outside the declared list.
const MySQLDumpScript = `set -u
D=` + CurrentDir + `
DATA=/var/lib/mysql
umask 077
rm -rf "$D" && mkdir -p "$D" || exit 1
fail() { printf '%s\n' "$1" >&2; printf 'complete\tfalse\nerror\t%s\n' "$1" >> "$D/manifest"; exit 1; }
printf 'format\t` + MySQLFormat + `\nstarted\t%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$D/manifest" || exit 1
need=$(du -sk "$DATA" 2>/dev/null | cut -f1)
logs=$(du -ck "$DATA"/binlog.* "$DATA/#innodb_redo" "$DATA"/ib_logfile* 2>/dev/null | tail -n 1 | cut -f1)
[ -n "$need" ] || fail "measuring the data directory failed"
need=$((need - ${logs:-0}))
total=$(df -Pk ` + MountPath + ` | awk 'NR==2 {print $2}')
free=$(df -Pk ` + MountPath + ` | awk 'NR==2 {print $4}')
reserve=0
if [ "$(df -P "$DATA" | awk 'NR==2 {print $1}')" = "$(df -P ` + MountPath + ` | awk 'NR==2 {print $1}')" ]; then
  reserve=$((total / 10)); [ "$reserve" -gt 2097152 ] || reserve=2097152
fi
[ "$free" -gt $((need + reserve)) ] || fail "the dump volume has ${free} KiB free. The data needs ${need} KiB, and ${reserve} KiB must stay free"
` + mysqlPassword + `query() { ` + mysqlQuery + ` "$@"; }
odd=$(query <<'SQL'
SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name NOT IN ` + mysqlSystemSchemas + ` AND
  (INSTR(schema_name, CHAR(9)) > 0 OR INSTR(schema_name, CHAR(10)) > 0 OR INSTR(schema_name, CHAR(13)) > 0 OR
   INSTR(schema_name, CHAR(34)) > 0 OR INSTR(schema_name, CHAR(39)) > 0 OR INSTR(schema_name, CHAR(92)) > 0);
SQL
) || fail "listing databases failed"
[ "$odd" = 0 ] || fail "a database name contains a quotation mark, backslash, line break or tab, which a dump cannot handle"
state() { query <<'SQL'
` + mysqlObjects + ` ORDER BY 1, 2, 3;
SQL
}
state > "$D/before" || fail "listing tables failed"
query -r > "$D/databases" <<'SQL' || fail "listing databases failed"
SELECT schema_name FROM information_schema.schemata WHERE schema_name NOT IN ` + mysqlSystemSchemas + ` ORDER BY 1;
SQL
other=$(awk -F'\t' '$1 == "table" && $4 != "InnoDB" { printf "%s%s.%s (%s)", sep, $2, $3, $4; sep = ", " }' "$D/before") || fail "checking the table engines failed"
[ -z "$other" ] || fail "these tables do not use InnoDB, so a dump cannot capture them consistently: $other"
query -r > "$D/defaults" <<'SQL' || fail "reading the database defaults failed"
SELECT CONCAT('CREATE DATABASE IF NOT EXISTS ', q, '; ALTER DATABASE ', q, ' CHARACTER SET ', c, ' COLLATE ', d, ';')
FROM (SELECT CONCAT(CHAR(96), REPLACE(schema_name, CHAR(96), REPEAT(CHAR(96), 2)), CHAR(96)) AS q, default_character_set_name AS c, default_collation_name AS d
  FROM information_schema.schemata WHERE schema_name NOT IN ` + mysqlSystemSchemas + `) AS s;
SQL
cut -f1-3 "$D/before" > "$D/names" && LC_ALL=C sort "$D/names" > "$D/` + MySQLObjectsFile + `" && [ -s "$D/` + MySQLObjectsFile + `" ] || fail "recording the tables failed"
set --
while IFS= read -r db; do
  set -- "$@" "$db"
  printf 'database\t%s\n' "$db" >> "$D/manifest" || exit 1
done < "$D/databases"
[ $# -gt 0 ] || fail "the server has no user database"
[ "$(printf '%s\n' "$@" | LC_ALL=C sort)" = "$(grep '^database' "$D/` + MySQLObjectsFile + `" | cut -f2)" ] || fail "reading the list of databases failed"
{
  cat "$D/defaults" && mysqldump -uroot --single-transaction --skip-add-drop-table --max-allowed-packet=1G --routines --triggers --events --hex-blob --no-tablespaces \
    --set-gtid-purged=OFF --default-character-set=utf8mb4 --databases -- "$@" 2> "$D/errors"
  echo $? > "$D/rc"
} | while IFS= read -r line; do
  case "$line" in
  "/*!40101 SET "*"SQL_MODE='NO_AUTO_VALUE_ON_ZERO' */;")
    printf '%s\n' "${line%\' \*/;},ALLOW_INVALID_DATES' */;" && cat && echo 0 > "$D/mode"
    break ;;
  "USE "*) echo missing > "$D/mode"; break ;;
  esac
  printf '%s\n' "$line"
done | gzip -1 > "$D/` + MySQLDumpFile + `"
zip=$?
mode=$(cat "$D/mode" 2>/dev/null)
[ "$mode" != missing ] || fail "mysqldump wrote no SQL mode line that can be changed"
rc=$(cat "$D/rc" 2>/dev/null)
[ "${rc:-missing}" = 0 ] || fail "mysqldump failed: $(tail -n 1 "$D/errors" 2>/dev/null)"
[ "$zip" = 0 ] || fail "compressing the dump failed"
[ "$mode" = 0 ] || fail "setting the SQL mode of the dump failed"
state > "$D/after" || fail "listing tables failed"
before=$(sha256sum < "$D/before") && after=$(sha256sum < "$D/after") && [ -n "$before" ] || fail "comparing the tables failed"
[ "$before" = "$after" ] || fail "tables or other objects changed during the dump"
rm -f "$D/before" "$D/after" "$D/names" "$D/databases" "$D/defaults" "$D/errors" "$D/rc" "$D/mode"
for f in ` + MySQLDumpFile + ` ` + MySQLObjectsFile + `; do
  sum=$(sha256sum "$D/$f" | cut -d' ' -f1)
  size=$(wc -c < "$D/$f" | tr -d ' ')
  [ "${#sum}" = 64 ] || fail "computing the checksum of $f failed"
  printf 'file\t%s\t%s\t%s\n' "$f" "$size" "$sum" >> "$D/manifest" || exit 1
done
printf 'finished\t%s\ncomplete\ttrue\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >> "$D/manifest" || exit 1
`

// MySQLDrillScript verifies both checksums and reloads the dump in a disposable
// drill copy. Never run it on a live service. It drops the listed databases
// first to reuse their space. It compares checksums because the MySQL image
// lacks cmp.
//
// Run MySQLPauseEventsScript first. The final check requires the event
// scheduler to report OFF or DISABLED.
//
// As in the Postgres drill, read the result line even on exit status zero.
// It reports a missing or incomplete dump, a failed check, or success with
// the table count. Missing expiring events and extra objects are allowed.
const MySQLDrillScript = `D=` + CurrentDir + `
[ -f "$D/manifest" ] || { echo KIPPER_DUMP_NONE; exit 0; }
tab=$(printf '\t')
if [ "$(tail -n 1 "$D/manifest")" != "complete${tab}true" ] || [ "$(head -n 1 "$D/manifest")" != "format${tab}` + MySQLFormat + `" ]; then
  echo KIPPER_DUMP_INCOMPLETE; exit 0
fi
bad() { printf 'KIPPER_DUMP_BAD\tall databases\t%s\n' "$1"; exit 0; }
for f in ` + MySQLDumpFile + ` ` + MySQLObjectsFile + `; do
  want=$(grep "^file${tab}$f${tab}" "$D/manifest" | cut -f4)
  [ "${#want}" = 64 ] && [ "$(sha256sum "$D/$f" 2>/dev/null | cut -d' ' -f1)" = "$want" ] || bad "$f does not match its recorded checksum"
done
[ "$(grep "^database${tab}" "$D/manifest" | cut -f2 | LC_ALL=C sort)" = "$(grep "^database${tab}" "$D/` + MySQLObjectsFile + `" | cut -f2)" ] || bad "the manifest and the object list name different databases"
` + mysqlPassword + `W=$(mktemp -d) || exit 1
trap 'rm -rf "$W"' EXIT
echo 'SET FOREIGN_KEY_CHECKS = 0;' > "$W/drop"
grep "^database${tab}" "$D/manifest" | cut -f2 | while IFS= read -r db; do
  name=$(printf '%s' "$db" | sed 's/` + "`/``" + `/g')
  printf 'DROP DATABASE IF EXISTS ` + "`%s`" + `;\n' "$name"
done >> "$W/drop"
` + mysqlLoad + ` < "$W/drop" 2> "$W/err" || bad "clearing the drill's copy failed: $(tail -n 1 "$W/err")"
cat > "$W/load" <<'SCRIPT' || exit 1
` + MySQLLoadScript + `SCRIPT
sh "$W/load" < "$D/` + MySQLDumpFile + `" 2> "$W/err" || bad "loading failed: $(tail -n 1 "$W/err")"
sh -s > "$W/objects" 2> "$W/err" <<'SCRIPT' || bad "listing the restored tables failed: $(tail -n 1 "$W/err")"
` + MySQLObjectsScript + `SCRIPT
LC_ALL=C comm -23 "$D/` + MySQLObjectsFile + `" "$W/objects" > "$W/diff" || bad "comparing the restored tables failed"
missing=$(awk -F'\t' '$1 != "` + MySQLExpiringEvent + `" && !n++ { gsub(/\t/, " "); print }' "$W/diff") || bad "comparing the restored tables failed"
[ -z "$missing" ] || bad "this object is missing or different after the load: $missing"
case "$(mysql -uroot -N -B -e "SELECT @@GLOBAL.event_scheduler" 2>/dev/null)" in
  OFF|DISABLED) ;;
  *) bad "scheduled events were not paused or kip could not verify their status after the test restore. A MySQL restart may have reenabled events, which could have changed rows" ;;
esac
printf 'KIPPER_DUMP_OK\tall databases\t%s\n' "$(grep -c "^table${tab}" "$D/` + MySQLObjectsFile + `")"
`
