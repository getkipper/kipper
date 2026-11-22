package installer

import (
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	leakedObjectData = "object-data-that-stays-on-the-server"
	serverNodesQuery = "kubectl get nodes -l " + ServerNodeLabel + " --request-timeout=30s -o name"
)

// exitStatusOne is an error with an exit code, as the runners return.
type exitStatusOne struct{}

func (exitStatusOne) Error() string { return "exit status 1" }
func (exitStatusOne) ExitCode() int { return 1 }

// leakyRunner answers the commands in ok and fails every other one the way the
// ssh runner does, repeating the command's output in its error.
type leakyRunner struct{ ok map[string]string }

func (r leakyRunner) Run(command string) (string, error) {
	if out, found := r.ok[command]; found {
		return out, nil
	}
	return leakedObjectData + "\n", fmt.Errorf("running %q: %w: %s", command, exitStatusOne{}, leakedObjectData)
}

func (r leakyRunner) RunStdin(command string, _ io.Reader) (string, error) { return r.Run(command) }

func TestVolumeEncryptionReadsKeepCommandOutputOutOfErrors(t *testing.T) {
	cases := map[string]struct {
		ok   map[string]string
		read func(CommandRunner) error
		want string
	}{
		"share-manager pods": {read: func(c CommandRunner) error { _, err := shareManagerPods(c); return err }},
		"persistent volume classes": {
			ok:   map[string]string{shareManagerPodsQuery: "", serverNodesQuery: ""},
			read: func(c CommandRunner) error { _, err := ReadOffServerShareManagers(c); return err },
		},
		"storage classes for share managers": {
			ok:   map[string]string{shareManagerPodsQuery: "", serverNodesQuery: "", shareManagerVolumeClassQuery: ""},
			read: func(c CommandRunner) error { _, err := ReadOffServerShareManagers(c); return err },
		},
		"pending claims": {read: func(c CommandRunner) error { _, err := pendingClaimsOn(c, singleCopyClass); return err }},
		"pin policy":     {read: shareManagerPinBound},
		"pin binding": {
			ok:   map[string]string{shareManagerPinPolicyQuery: shareManagerPinPolicyName},
			read: shareManagerPinBound,
		},
		"kip classes":        {read: encryptedStorageWithoutRecord},
		"encryption setting": {read: func(c CommandRunner) error { _, err := volumeEncryptionSetting(c); return err }},
		"longhorn volumes": {read: func(c CommandRunner) error {
			_, err := longhornVolumesByEncryption(c, true)
			return err
		}},
		"unfinished backups": {read: refuseUnfinishedBackups},
		"backup schedules": {read: func(c CommandRunner) error {
			_, err := schedulesWithoutShareManagerExclusion(c)
			return err
		}},
		"pin drift": {read: func(c CommandRunner) error { _, err := shareManagerPinDrift(c); return err }},
		"class existence": {read: func(c CommandRunner) error {
			_, _, err := kipLonghornClassesExist(c)
			return err
		}},
		"csi plugin": {read: func(c CommandRunner) error { _, err := csiPluginBlocker(c); return err }},
		"node preparation": {
			ok: map[string]string{
				"k3s secrets-encrypt status": "Encryption Status: Disabled, no configuration file found\n",
				longhornRecordQuery:          "",
				longhornImageQuery:           "",
				longhornRunningQuery:         "",
				longhornCRDQuery:             "",
				csiPluginQuery:               "",
			},
			read: func(c CommandRunner) error { _, err := VolumeEncryptionBlockers(c); return err },
			want: "storage records",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := tc.read(leakyRunner{ok: tc.ok})
			require.Error(t, err)
			assert.NotContains(t, err.Error(), leakedObjectData)
			assert.Contains(t, err.Error(), "exit status 1")
			if tc.want != "" {
				assert.Contains(t, err.Error(), tc.want)
			}
		})
	}
}
