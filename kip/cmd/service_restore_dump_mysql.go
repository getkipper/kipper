package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	utilexec "k8s.io/client-go/util/exec"

	"github.com/getkipper/kipper/controller/pkg/consistentdump"
)

// exitCodeKilled is the shell status for SIGKILL. Exceeding the container's
// memory limit is one possible cause.
const exitCodeKilled = 137

type mysqlRestorer struct {
	flags     string
	databases []string
	dump      dumpEntry
	objects   string
}

// parseMySQLDumpManifest returns the dump and object list with their checksums,
// followed by database names in manifest order. It requires a complete MySQL
// manifest with both checksums and at least one database.
func parseMySQLDumpManifest(manifest string) (files []dumpEntry, databases []string, err error) {
	lines := strings.Split(strings.TrimRight(manifest, "\n"), "\n")
	if lines[0] != "format\t"+consistentdump.MySQLFormat {
		return nil, nil, errors.New("the dump manifest has an unknown format")
	}
	if lines[len(lines)-1] != "complete\ttrue" {
		return nil, nil, requireCompleteDump(manifest)
	}
	sums := map[string]string{}
	for _, line := range lines {
		f := strings.Split(line, "\t")
		switch {
		case f[0] == "database" && len(f) == 2:
			databases = append(databases, f[1])
		case f[0] == "file" && len(f) == 4 && len(f[3]) == 64:
			sums[f[1]] = f[3]
		}
	}
	for _, name := range []string{consistentdump.MySQLDumpFile, consistentdump.MySQLObjectsFile} {
		if sums[name] == "" {
			return nil, nil, fmt.Errorf("the dump manifest has no checksum for %s", name)
		}
		files = append(files, dumpEntry{Database: "all databases", File: name, SHA256: sums[name]})
	}
	if len(databases) == 0 {
		return nil, nil, errors.New("the dump manifest records no database")
	}
	return files, databases, nil
}

func (r *mysqlRestorer) requireEmpty(ctx context.Context, dst podExecFunc, target string) error {
	objects, err := mysqlObjects(ctx, dst)
	if err != nil {
		return fmt.Errorf("checking that %s is empty: %w", target, err)
	}
	for _, line := range sortedLines(objects) {
		kind, rest, _ := strings.Cut(line, "\t")
		if kind != "database" {
			return fmt.Errorf("target service %s already holds %s %s. Restore into a new, empty service", target, kind, strings.ReplaceAll(rest, "\t", "."))
		}
	}
	return nil
}

func (r *mysqlRestorer) verify(ctx context.Context, src podExecFunc, earliest time.Time) error {
	text, err := readDumpManifest(ctx, src)
	if err != nil {
		return err
	}
	files, databases, err := parseMySQLDumpManifest(text)
	if err != nil {
		return err
	}
	if err := requireDumpFrom(text, earliest); err != nil {
		return err
	}
	if err := verifyDumpChecksums(ctx, src, files); err != nil {
		return err
	}
	var stdout, stderr bytes.Buffer
	if err := src(ctx, []string{"cat", path.Join(drillDumpDir, consistentdump.MySQLObjectsFile)}, nil, &stdout, &stderr); err != nil {
		return fmt.Errorf("could not read the object list saved with the dump: %s", lastLine(stderr.String()))
	}
	r.databases, r.dump, r.objects = databases, files[0], stdout.String()
	var recorded []string
	for _, line := range sortedLines(r.objects) {
		if f := strings.Split(line, "\t"); f[0] == "database" && len(f) == 3 {
			recorded = append(recorded, f[1])
		}
	}
	slices.Sort(r.databases)
	slices.Sort(recorded)
	if !slices.Equal(r.databases, recorded) {
		return errors.New("the dump manifest and the object list name different databases")
	}
	return nil
}

func (r *mysqlRestorer) load(ctx context.Context, src, dst podExecFunc, target string) ([]string, error) {
	if err := r.requireEmpty(ctx, dst, target); err != nil {
		return nil, err
	}
	again := fmt.Sprintf("MySQL cannot roll back a load. Scheduled events may still be paused. Use a new, empty service with another name for the next try. Delete %s once you have checked that it holds nothing you need", target)
	scheduler, err := runMySQLScript(ctx, dst, consistentdump.MySQLPauseEventsScript)
	if err != nil {
		return nil, fmt.Errorf("could not pause scheduled events in %s: %w. Nothing was loaded. Events may still be paused. Run kip service restart %s%s to restore the scheduler's configured setting", target, err, target, r.flags)
	}
	stderr, loadErr, err := streamDump(ctx, src, dst, r.dump, []string{"sh", "-c", consistentdump.MySQLLoadScript})
	if err != nil {
		return nil, fmt.Errorf("%w. %s", err, again)
	}
	var exitErr utilexec.ExitError
	switch {
	case loadErr != nil && (strings.Contains(stderr, "Lost connection to MySQL server") || errors.As(loadErr, &exitErr) && exitErr.ExitStatus() == exitCodeKilled):
		return nil, fmt.Errorf("the MySQL load in %s stopped, most likely because it ran out of memory. In addition to its usual memory, MySQL needs about 15 times the size of the largest individual value during a load. %s. Give the new service more --memory", target, again)
	case loadErr != nil && errors.As(loadErr, &exitErr):
		return nil, fmt.Errorf("loading the dump failed: %s. %s", lastLine(stderr), again)
	case loadErr != nil:
		return nil, fmt.Errorf("the connection to the target failed during the load: %w. %s", loadErr, again)
	}

	restored, err := mysqlObjects(ctx, dst)
	if err != nil {
		return nil, fmt.Errorf("listing the restored objects: %w. %s", err, again)
	}
	have := map[string]bool{}
	for _, line := range sortedLines(restored) {
		have[line] = true
	}
	tables := 0
	for _, line := range sortedLines(r.objects) {
		if event, expiring := strings.CutPrefix(line, consistentdump.MySQLExpiringEvent+"\t"); expiring && !have[line] {
			fmt.Printf("  ·  event %s is not in %s. By default, MySQL drops events when their schedules end\n", strings.ReplaceAll(event, "\t", "."), target)
			continue
		}
		if !have[line] {
			return nil, fmt.Errorf("this object is missing or different after the load: %s. %s", strings.ReplaceAll(line, "\t", " "), again)
		}
		if strings.HasPrefix(line, "table\t") {
			tables++
		}
		delete(have, line)
	}
	for _, line := range sortedLines(restored) {
		if have[line] && !strings.HasPrefix(line, "database\t") {
			return nil, fmt.Errorf("%s holds something that the dump does not contain, so another client wrote to it during the restore: %s. %s", target, strings.ReplaceAll(line, "\t", " "), again)
		}
	}
	now, err := runMySQLScript(ctx, dst, consistentdump.MySQLEventSchedulerScript)
	if err != nil {
		return nil, fmt.Errorf("checking whether scheduled events are still paused: %w. %s", err, again)
	}
	// A restart or another client can reenable events while the dump loads.
	if now = strings.TrimSpace(now); now != "OFF" && now != "DISABLED" {
		return nil, fmt.Errorf("scheduled events appear to be active again in %s. They likely resumed because MySQL restarted, so they may have changed the restored rows. %s", target, again)
	}
	fmt.Printf("  ✔  restored all databases and verified every recorded table (%d)\n", tables)
	if err := warnAboutMissingDefiners(ctx, dst); err != nil {
		return nil, err
	}
	if was := strings.TrimSpace(scheduler); was != "ON" {
		fmt.Printf("  ⚠  The event scheduler on %s was already %s before the restore, so scheduled events remain inactive\n", target, was)
		if was == "OFF" {
			fmt.Println("     An earlier restore attempt may have paused it. Restart the service to restore the default setting.")
		}
		return r.databases, nil
	}
	if _, err := runMySQLScript(ctx, dst, consistentdump.MySQLResumeEventsScript); err != nil {
		return nil, fmt.Errorf("the dump is restored, but kip could not resume scheduled events on %s. Restart the service with kip service restart %s%s or set event_scheduler to ON. The attempt failed with %w", target, target, r.flags, err)
	}
	return r.databases, nil
}

func mysqlObjects(ctx context.Context, exec podExecFunc) (string, error) {
	return runMySQLScript(ctx, exec, consistentdump.MySQLObjectsScript)
}

func runMySQLScript(ctx context.Context, exec podExecFunc, script string) (string, error) {
	var stdout, stderr bytes.Buffer
	if err := exec(ctx, []string{"sh", "-c", script}, nil, &stdout, &stderr); err != nil {
		return "", fmt.Errorf("%w: %s", err, lastLine(stderr.String()))
	}
	return stdout.String(), nil
}

func warnAboutMissingDefiners(ctx context.Context, dst podExecFunc) error {
	definers, err := runMySQLScript(ctx, dst, consistentdump.MySQLMissingDefinersScript)
	if err != nil {
		return fmt.Errorf("the dump is restored, but scheduled events remain paused because kip could not check the definer accounts: %w", err)
	}
	if missing := sortedLines(definers); len(missing) > 0 {
		fmt.Printf("  ⚠  Some views, routines, triggers, or events run under missing accounts (%s). These objects will fail until you create the accounts and grant them access.\n", strings.Join(missing, ", "))
	}
	return nil
}
