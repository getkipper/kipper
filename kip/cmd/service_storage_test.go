package cmd

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getkipper/kipper/kip/internal/installer"
	"github.com/getkipper/kipper/kip/internal/service"
)

func TestMoveConsentNeedsAnAnswer(t *testing.T) {
	plan := installer.MovePlan{Namespace: "shop", Service: "db", UsedBytes: 3 << 30, Entries: 1382, TargetSize: "4Gi", DumpClaim: "db-dump", BackupAge: 4 * time.Hour, Downtime: 9 * time.Minute}
	never := func(string) (bool, error) { t.Fatal("no prompt expected"); return false, nil }

	out := &bytes.Buffer{}
	ok, err := moveConsent(out, never, false, true)(plan)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Contains(t, out.String(), "3Gi of data in 1382 files and directories")
	assert.Contains(t, out.String(), "4h0m0s ago")
	assert.Contains(t, out.String(), "db-dump")
	assert.Contains(t, out.String(), "stays stopped until the copy is verified")
	assert.Contains(t, out.String(), "db will be stopped for about 9 minutes")
	assert.Contains(t, out.String(), "read back from a fresh mount")

	_, err = moveConsent(&bytes.Buffer{}, never, false, false)(plan)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--yes")

	asked := ""
	ok, err = moveConsent(&bytes.Buffer{}, func(p string) (bool, error) { asked = p; return false, nil }, true, false)(plan)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Contains(t, asked, "Stop db")

	out.Reset()
	plan.NoBackup = true
	_, _ = moveConsent(out, never, false, true)(plan)
	assert.Contains(t, out.String(), "no backups")
}

func TestMoveRoomCheckRefusesWhatItCannotConfirm(t *testing.T) {
	var seen []service.NewVolume
	check := func(warning string, err error) func([]service.NewVolume) (string, error) {
		return func(v []service.NewVolume) (string, error) { seen = v; return warning, err }
	}
	require.NoError(t, refuseMoveWithoutRoom(check("", nil), "shop", "db", 1, 4<<30, 4<<30))
	require.Len(t, seen, 2, "the replacement dump volume needs room too")
	for _, v := range seen {
		assert.Empty(t, v.Claim, "the existing local claims must not make the check skip the new volumes")
		assert.Equal(t, int64(4<<30), v.Bytes)
	}
	require.NoError(t, refuseMoveWithoutRoom(check("", nil), "shop", "db", 1, 4<<30, 0))
	assert.Len(t, seen, 1)

	err := refuseMoveWithoutRoom(check("storage room was not checked: timeout", nil), "shop", "db", 1, 1, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not checked")
	assert.Error(t, refuseMoveWithoutRoom(check("", errors.New("not enough room")), "shop", "db", 1, 1, 0))
}

func TestEncryptConsentNamesWhatHappens(t *testing.T) {
	plan := installer.MovePlan{Namespace: "shop", Service: "db", UsedBytes: 512 << 20, TargetSize: "2Gi", DumpClaim: "db-dump", BackupAge: 4 * time.Hour, Downtime: 4 * time.Minute, Copies: 2}
	out := &bytes.Buffer{}
	_, err := encryptConsent(out, nil, false, false)(plan)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--yes")
	for _, want := range []string{"encrypted volume", "About 512Mi", "2Gi volume with 2 copies", "db-dump", "until the next backup", "4h0m0s ago", "about 4 minutes", "kip cluster storage prune"} {
		assert.Contains(t, out.String(), want)
	}

	out.Reset()
	plan.Copies, plan.DumpClaim = 1, ""
	ok, err := encryptConsent(out, nil, false, true)(plan)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.NotContains(t, out.String(), "copies")
	assert.NotContains(t, out.String(), "dump volume")
}

func TestEncryptRoomCheckCountsTheDataVolumesCopies(t *testing.T) {
	var seen []service.NewVolume
	check := func(v []service.NewVolume) (string, error) { seen = v; return "", nil }
	require.NoError(t, refuseMoveWithoutRoom(check, "shop", "db", 2, 1<<30, 1<<30))
	require.Len(t, seen, 2)
	assert.Equal(t, int32(2), seen[0].Copies)
	assert.Equal(t, int32(1), seen[1].Copies, "a dump volume has one copy")
}

func TestServiceStorageCommandsTakeTheSameFlags(t *testing.T) {
	for _, flag := range []string{"project", "environment", "no-backup", "rollback", "yes", "ssh-key"} {
		assert.NotNil(t, serviceStorageEncryptCmd.Flags().Lookup(flag), flag)
		assert.NotNil(t, serviceStorageLonghornCmd.Flags().Lookup(flag), flag)
	}
	assert.Contains(t, serviceStorageEncryptCmd.Flags().Lookup("rollback").Usage, "unencrypted volume")
	assert.Contains(t, serviceStorageLonghornCmd.Flags().Lookup("rollback").Usage, "local volume")
}
