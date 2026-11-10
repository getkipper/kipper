package installer

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stepLog records the enable steps a run calls and fails the one named in fail.
type stepLog struct {
	rec       *VolumeEncryptionRecord
	fail      string
	plaintext []string
	offServer []OffServerShareManager
	newKey    string
	move      bool
	moved     []MovedShareManager
	left      []OffServerShareManager
	calls     []string
}

func (l *stepLog) step(name string) error {
	l.calls = append(l.calls, name)
	if l.fail == name {
		return errors.New(name + " failed")
	}
	return nil
}

func (l *stepLog) steps() enableSteps {
	s := l.baseSteps()
	if l.move {
		s.moveShareManagers = func() ([]MovedShareManager, []OffServerShareManager, error) {
			if err := l.step("move share managers"); err != nil {
				return nil, nil, err
			}
			return l.moved, l.left, nil
		}
	}
	return s
}

func (l *stepLog) baseSteps() enableSteps {
	return enableSteps{
		readRecord: func() (*VolumeEncryptionRecord, error) {
			if err := l.step("read record"); err != nil {
				return nil, err
			}
			return l.rec, nil
		},
		preconditions: func() error { return l.step("preconditions") },
		ready:         func() error { return l.step("ready") },
		pin:           func() error { return l.step("pin") },
		shareManagers: func() ([]OffServerShareManager, error) {
			if err := l.step("share managers"); err != nil {
				return nil, err
			}
			return l.offServer, nil
		},
		key: func(rec *VolumeEncryptionRecord) (VolumeEncryptionRecord, error) {
			if err := l.step("key"); err != nil {
				return VolumeEncryptionRecord{}, err
			}
			if rec != nil {
				out := *rec
				if l.newKey != "" {
					out.Fingerprint, out.Exported = l.newKey, false
				}
				return out, nil
			}
			return VolumeEncryptionRecord{State: "enabling", Fingerprint: testVolumeKeyFP}, nil
		},
		backups: func(rec *VolumeEncryptionRecord) error {
			if err := l.step("backups"); err != nil {
				return err
			}
			rec.BackupsChecked = true
			return nil
		},
		classes: func() error { return l.step("classes") },
		waitForClaims: func() ([]string, error) {
			if err := l.step("wait for claims"); err != nil {
				return nil, err
			}
			return l.plaintext, nil
		},
		listPlaintext: func() ([]string, error) {
			if err := l.step("list plaintext"); err != nil {
				return nil, err
			}
			return l.plaintext, nil
		},
		turnOn: func(rec *VolumeEncryptionRecord) error {
			if err := l.step("turn on"); err != nil {
				return err
			}
			rec.State = "on"
			return nil
		},
	}
}

var (
	freshEnableOrder    = []string{"read record", "preconditions", "pin", "share managers", "key", "backups", "classes", "wait for claims", "turn on"}
	resumedEnableOrder  = []string{"read record", "ready", "pin", "share managers", "key", "backups", "classes", "wait for claims", "turn on"}
	finishedEnableOrder = []string{"read record", "ready", "pin", "share managers", "key", "backups", "classes", "list plaintext", "turn on"}
	movingEnableOrder   = append(append([]string{}, finishedEnableOrder...), "move share managers")
)

func resumedRecord() *VolumeEncryptionRecord {
	return &VolumeEncryptionRecord{State: "enabling", Fingerprint: testVolumeKeyFP, StartedAt: "2026-11-10T09:00:00Z"}
}

func finishedRecord() *VolumeEncryptionRecord {
	return &VolumeEncryptionRecord{State: "on", Fingerprint: testVolumeKeyFP, Exported: true, BackupsChecked: true}
}

func TestEnableRunsEveryStepInOrderOnAFreshCluster(t *testing.T) {
	l := &stepLog{plaintext: []string{"shop/data-db-0"}}
	got, err := l.steps().run()
	require.NoError(t, err)
	assert.Equal(t, freshEnableOrder, l.calls, "the pin proof runs before the key step writes the record")
	assert.Equal(t, EnableResult{Fingerprint: testVolumeKeyFP, Plaintext: []string{"shop/data-db-0"}}, got)
}

func TestEnableResumesAnUnfinishedRunWithoutTheFreshStartChecks(t *testing.T) {
	l := &stepLog{rec: resumedRecord()}
	got, err := l.steps().run()
	require.NoError(t, err)
	assert.Equal(t, resumedEnableOrder, l.calls, "a resume checks readiness but not Pending claims")
	assert.Equal(t, EnableResult{Fingerprint: testVolumeKeyFP}, got)
}

func TestEnableOnAClusterThatIsOnChecksTheBackupsButSkipsTheWait(t *testing.T) {
	l := &stepLog{rec: finishedRecord(), plaintext: []string{"shop/data-db-0"}}
	got, err := l.steps().run()
	require.NoError(t, err)
	assert.Equal(t, finishedEnableOrder, l.calls)
	assert.Equal(t, EnableResult{Fingerprint: testVolumeKeyFP, Exported: true, Plaintext: []string{"shop/data-db-0"}, WasOn: true}, got)
}

func TestEnableWithoutTheMoveOptionOnlyReportsShareManagersOutsideTheServers(t *testing.T) {
	off := []OffServerShareManager{{Pod: "share-manager-pvc-a", Node: "worker-1", Volume: "pvc-a"}}
	l := &stepLog{rec: finishedRecord(), offServer: off}
	got, err := l.steps().run()
	require.NoError(t, err)
	assert.Equal(t, off, got.OffServer)
	assert.NotContains(t, l.calls, "move share managers", "install and node growth never restart a share manager")
}

func TestEnableMovesShareManagersAfterTheClassesAreRepaired(t *testing.T) {
	moved := []MovedShareManager{{Pod: "share-manager-pvc-a", Volume: "pvc-a", From: "worker-1", To: "server-1"}}
	left := []OffServerShareManager{{Pod: "share-manager-pvc-b", Node: "worker-1", Volume: "pvc-b", Class: "custom"}}
	l := &stepLog{rec: finishedRecord(), move: true, moved: moved, left: left,
		offServer: []OffServerShareManager{{Pod: "share-manager-pvc-a", Node: "worker-1", Volume: "pvc-a"}}}
	got, err := l.steps().run()
	require.NoError(t, err)
	assert.Equal(t, movingEnableOrder, l.calls)
	assert.Equal(t, moved, got.Moved)
	assert.Equal(t, left, got.OffServer, "the fresh read after the move replaces the first one")
}

func TestEnableOnlyMovesShareManagersWhenTheOptionAsksForIt(t *testing.T) {
	assert.Nil(t, clusterEnableSteps(nil, EnableOptions{}).moveShareManagers)
	assert.NotNil(t, clusterEnableSteps(nil, EnableOptions{MoveShareManagers: true}).moveShareManagers)
}

func TestEnableSaysWhenItReplacedALostKey(t *testing.T) {
	l := &stepLog{rec: finishedRecord(), newKey: "0123456789abcdef"}
	got, err := l.steps().run()
	require.NoError(t, err)
	assert.True(t, got.KeyReplaced)
	assert.Equal(t, "0123456789abcdef", got.Fingerprint)
	assert.False(t, got.Exported)

	l = &stepLog{rec: finishedRecord()}
	got, err = l.steps().run()
	require.NoError(t, err)
	assert.False(t, got.KeyReplaced)
}

func TestEnableStopsAtTheFirstFailingStep(t *testing.T) {
	for name, c := range map[string]struct {
		rec   func() *VolumeEncryptionRecord
		order []string
	}{
		"fresh":    {func() *VolumeEncryptionRecord { return nil }, freshEnableOrder},
		"resumed":  {resumedRecord, resumedEnableOrder},
		"finished": {finishedRecord, finishedEnableOrder},
		"moving":   {finishedRecord, movingEnableOrder},
	} {
		for i, failing := range c.order {
			l := &stepLog{rec: c.rec(), fail: failing, move: name == "moving"}
			_, err := l.steps().run()
			require.EqualError(t, err, failing+" failed", "%s, %s", name, failing)
			assert.Equal(t, c.order[:i+1], l.calls, "%s: nothing runs after %s fails", name, failing)
		}
	}
}
