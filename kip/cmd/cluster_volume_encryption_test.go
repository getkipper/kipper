package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getkipper/kipper/kip/internal/installer"
)

func TestEnableCommandIsRegisteredWithItsFlags(t *testing.T) {
	found, _, err := clusterCmd.Find([]string{"volume-encryption", "enable"})
	require.NoError(t, err)
	assert.Equal(t, clusterVolumeEncryptionEnableCmd, found)
	for _, name := range []string{"displaced", "yes", "claim-timeout", "ssh-key"} {
		assert.NotNil(t, clusterVolumeEncryptionEnableCmd.Flags().Lookup(name), "--%s", name)
	}
	timeout, err := clusterVolumeEncryptionEnableCmd.Flags().GetDuration("claim-timeout")
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, timeout)
}

func TestEnableConsentNeedsYesWithoutATerminal(t *testing.T) {
	var out bytes.Buffer
	err := confirmEnable(strings.NewReader("y\n"), &out, false, false)
	require.EqualError(t, err, "turning on volume encryption requires confirmation. Pass --yes")
	assert.Contains(t, out.String(), "cannot be turned off again")

	out.Reset()
	require.NoError(t, confirmEnable(strings.NewReader(""), &out, false, true))
	require.NoError(t, confirmEnable(strings.NewReader("y\n"), &out, true, false))
	assert.EqualError(t, confirmEnable(strings.NewReader("\n"), &out, true, false), "canceled")
}

func TestKeyAdoptionIsAskedOnlyInATerminalAndIgnoresYes(t *testing.T) {
	assert.Nil(t, adoptionPrompt(strings.NewReader("y\n"), &bytes.Buffer{}, false), "no terminal, so the installer refuses adoption")

	var out bytes.Buffer
	confirm := adoptionPrompt(strings.NewReader("\n"), &out, true)
	require.NotNil(t, confirm)
	assert.EqualError(t, confirm("The Secret holds a key kip did not create."), "canceled")
	assert.Contains(t, out.String(), "The Secret holds a key kip did not create.")
	assert.NoError(t, adoptionPrompt(strings.NewReader("yes\n"), &out, true)("note"))
}

func TestEnableReportsTheKeyExportAndPlaintextVolumes(t *testing.T) {
	cases := map[string]struct {
		res     installer.EnableResult
		want    []string
		wantNot []string
	}{
		"turned on, never exported": {
			installer.EnableResult{Fingerprint: "25134bdc72c5e564", Plaintext: []string{"shop/data-db-0", "pvc-9 (no claim)"}},
			[]string{
				"⚠  Volume encryption is on for new Longhorn volumes. Key fingerprint 25134bdc72c5e564",
				"⚠  " + installer.UnexportedKeyWarning,
				"a deleted key Secret cannot be restored",
				"·  2 Longhorn volumes are not encrypted. Encryption covers new volumes only, and 'kip status' keeps listing these:",
				"       shop/data-db-0\n       pvc-9 (no claim)\n",
			},
			nil,
		},
		"already on, exported, nothing plaintext": {
			installer.EnableResult{Fingerprint: "25134bdc72c5e564", Exported: true, WasOn: true},
			[]string{"✔  Volume encryption was already on for new Longhorn volumes, and every step checks out. Key fingerprint 25134bdc72c5e564"},
			[]string{"never exported", "not encrypted"},
		},
		"already on, a share manager off the servers": {
			installer.EnableResult{Fingerprint: "25134bdc72c5e564", Exported: true, WasOn: true,
				OffServer: []installer.OffServerShareManager{{Pod: "share-manager-pvc-a", Node: "worker-1", Volume: "pvc-a"}}},
			[]string{
				"⚠  Volume encryption was already on for new Longhorn volumes. Key fingerprint 25134bdc72c5e564",
				"✗  Encrypted share manager share-manager-pvc-a runs on node worker-1, which is not a server.",
			},
			[]string{"every step checks out", "✔"},
		},
		"already on, lost key replaced": {
			installer.EnableResult{Fingerprint: "0123456789abcdef", WasOn: true, KeyReplaced: true},
			[]string{
				"⚠  Volume encryption was already on for new Longhorn volumes. Key fingerprint 0123456789abcdef",
				"·  kip recorded a new key because the key Secret held no usable key and no encrypted volume needed the old one. Copies of the old key no longer match",
				"⚠  The volume encryption key was never exported.",
			},
			[]string{"every step checks out", "✔"},
		},
		"share managers moved to the servers": {
			installer.EnableResult{Fingerprint: "25134bdc72c5e564", Exported: true,
				Moved: []installer.MovedShareManager{{Pod: "share-manager-pvc-a", Volume: "pvc-a", From: "worker-1", To: "server-1"}}},
			[]string{
				"✔  Volume encryption is on for new Longhorn volumes. Key fingerprint 25134bdc72c5e564",
				"✔  Moved encrypted share manager share-manager-pvc-a of volume pvc-a from worker-1 to server server-1",
			},
			[]string{"✗", "⚠"},
		},
		"a share manager that did not reach a server": {
			installer.EnableResult{Fingerprint: "25134bdc72c5e564", Exported: true,
				Moved: []installer.MovedShareManager{{Pod: "share-manager-pvc-a", Volume: "pvc-a", From: "worker-1"}}},
			[]string{
				"⚠  Volume encryption is on for new Longhorn volumes. Key fingerprint 25134bdc72c5e564",
				"⚠  kip requested a restart of encrypted share manager share-manager-pvc-a of volume pvc-a on worker-1. It could not confirm a running replacement on a server. Run 'kip status' to see where it runs",
			},
			[]string{"✔"},
		},
		"one plaintext volume": {
			installer.EnableResult{Fingerprint: "25134bdc72c5e564", Exported: true, Plaintext: []string{"shop/data-db-0"}},
			[]string{"·  1 Longhorn volume is not encrypted."},
			nil,
		},
	}
	for name, c := range cases {
		var out bytes.Buffer
		reportEnable(&out, c.res)
		for _, w := range c.want {
			assert.Contains(t, out.String(), w, name)
		}
		for _, w := range c.wantNot {
			assert.NotContains(t, out.String(), w, name)
		}
	}
}

func TestEnableSummarySaysThatSharedVolumesPauseWhileTheirShareManagerMoves(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, confirmEnable(strings.NewReader(""), &out, false, true))
	assert.Contains(t, out.String(), "moves encrypted share managers that run outside the servers to a server. Apps on those shared volumes pause while each share manager moves")
}

func TestReplacementImportIsAskedOnlyInATerminal(t *testing.T) {
	assert.Nil(t, replacementImportPrompt(strings.NewReader("y\n"), &bytes.Buffer{}, false))

	var out bytes.Buffer
	confirm := replacementImportPrompt(strings.NewReader("\n"), &out, true)
	require.NotNil(t, confirm)
	assert.EqualError(t, confirm("kip cannot check the key."), "canceled")
	assert.Contains(t, out.String(), "kip cannot check the key.")
	assert.Contains(t, out.String(), "Write this key to the Secret?")
}

func TestImportReportsAKeyKipCouldNotCheck(t *testing.T) {
	cases := map[string]struct {
		res  installer.ImportResult
		want string
	}{
		"written": {installer.ImportResult{Changed: true, Unchecked: "0123456789abcdef"},
			"⚠  Wrote the key from key.txt (fingerprint 0123456789abcdef) to the Secret. kip had no recorded fingerprint to check it against. Run 'kip cluster volume-encryption enable' to record it"},
		"already there": {installer.ImportResult{Unchecked: "0123456789abcdef"},
			"⚠  The Secret already holds the key saved in key.txt (fingerprint 0123456789abcdef), which kip has not recorded. Run 'kip cluster volume-encryption enable' to record it"},
		"checked":   {installer.ImportResult{Changed: true}, "✔  Volume encryption key restored from key.txt"},
		"unchanged": {installer.ImportResult{}, "✔  The cluster already holds the key saved in key.txt. Nothing was changed"},
	}
	for name, c := range cases {
		var out bytes.Buffer
		reportImport(&out, "key.txt", "", c.res)
		assert.Contains(t, out.String(), c.want, name)
	}
}
