package installer

import "time"

// EnableOptions configures EnableVolumeEncryption. Displaced names a file saved
// by key export containing the Secret's current value, allowing its replacement.
// Confirm must return nil to adopt an unrecorded key when encrypted volumes
// exist. A nil callback indicates that no terminal is available and prevents
// adoption in that case. ClaimTimeout limits polling for Pending claims on kip's
// Longhorn classes. A nonpositive duration allows only the initial check.
// MoveShareManagers requests restarts after the classes are in place for
// encrypted share managers outside the servers whose classes select server
// nodes. Apps that mount their volumes pause while each share manager moves.
type EnableOptions struct {
	Displaced         string
	Confirm           func(note string) error
	ClaimTimeout      time.Duration
	MoveShareManagers bool
}

// EnableResult describes a completed enable run. Plaintext lists all unencrypted
// Longhorn volumes, sorted by the display names used by kip status. An empty
// list means all volumes are encrypted or there are no volumes. WasOn reports
// whether the record already marked encryption as on when the run started.
// KeyReplaced reports that the run recorded a key other than the one recorded
// before. OffServer lists encrypted share managers scheduled outside the servers
// that the run left in place. Moved lists the share managers whose restarts it
// requested, including moves it could not confirm.
type EnableResult struct {
	Fingerprint string
	Exported    bool
	Plaintext   []string
	WasOn       bool
	KeyReplaced bool
	OffServer   []OffServerShareManager
	Moved       []MovedShareManager
}

// EnableVolumeEncryption enables encryption for new Longhorn volumes, resumes
// an interrupted run, or checks an enabled cluster. The caller must hold the
// node lifecycle lease. Existing volumes retain their encryption settings.
//
// It checks readiness, applies and verifies the share-manager admission policy,
// lists encrypted share managers outside the servers, establishes and records
// the key, checks backups, replaces the StorageClasses, waits for Pending claims,
// and sets spec.volumeEncryption to on. A fresh run completes all read-only
// preconditions and policy checks before recording the key. Resuming skips the
// initial Pending-claim refusal. An enabled cluster still has its backup
// schedules checked and permits running backups without
// waiting for claims. With MoveShareManagers set, it then requests moves to
// servers for encrypted share managers whose classes select server nodes.
//
// Failures return a zero result and an error and may leave completed changes in
// place. Each step is safe to repeat, so a rerun can finish an interrupted run.
func EnableVolumeEncryption(client CommandRunner, opts EnableOptions) (EnableResult, error) {
	return clusterEnableSteps(client, opts).run()
}

type enableSteps struct {
	readRecord        func() (*VolumeEncryptionRecord, error)
	preconditions     func() error
	ready             func() error
	pin               func() error
	shareManagers     func() ([]OffServerShareManager, error)
	key               func(rec *VolumeEncryptionRecord) (VolumeEncryptionRecord, error)
	backups           func(rec *VolumeEncryptionRecord) error
	classes           func() error
	waitForClaims     func() ([]string, error)
	listPlaintext     func() ([]string, error)
	turnOn            func(rec *VolumeEncryptionRecord) error
	moveShareManagers func() ([]MovedShareManager, []OffServerShareManager, error)
}

func clusterEnableSteps(client CommandRunner, opts EnableOptions) enableSteps {
	s := enableSteps{
		readRecord:    func() (*VolumeEncryptionRecord, error) { return ReadVolumeEncryptionRecord(client) },
		preconditions: func() error { return enablePreconditions(client) },
		ready:         func() error { return refuseEncryptionBlockers(client) },
		pin:           func() error { return verifyShareManagerPin(client) },
		shareManagers: func() ([]OffServerShareManager, error) { return ReadOffServerShareManagers(client) },
		key: func(rec *VolumeEncryptionRecord) (VolumeEncryptionRecord, error) {
			return establishVolumeKey(client, rec, enableKeyOptions{Displaced: opts.Displaced, Confirm: opts.Confirm, Now: time.Now()})
		},
		backups:       func(rec *VolumeEncryptionRecord) error { return checkBackupsForEncryption(client, rec) },
		classes:       func() error { return ensureStorageClasses(client, defaultJoinTimeouts) },
		waitForClaims: func() ([]string, error) { return waitForEncryptedClaims(client, opts.ClaimTimeout) },
		listPlaintext: func() ([]string, error) { return plaintextVolumes(client) },
		turnOn:        func(rec *VolumeEncryptionRecord) error { return turnOnVolumeEncryption(client, rec) },
	}
	if opts.MoveShareManagers {
		s.moveShareManagers = func() ([]MovedShareManager, []OffServerShareManager, error) { return moveShareManagers(client) }
	}
	return s
}

func (s enableSteps) run() (EnableResult, error) {
	rec, err := s.readRecord()
	if err != nil {
		return EnableResult{}, err
	}
	check := s.ready
	if rec == nil {
		check = s.preconditions
	}
	if err := check(); err != nil {
		return EnableResult{}, err
	}
	if err := s.pin(); err != nil {
		return EnableResult{}, err
	}
	offServer, err := s.shareManagers()
	if err != nil {
		return EnableResult{}, err
	}
	keyRec, err := s.key(rec)
	if err != nil {
		return EnableResult{}, err
	}
	wasOn := rec != nil && rec.State == "on"
	if err := s.backups(&keyRec); err != nil {
		return EnableResult{}, err
	}
	if err := s.classes(); err != nil {
		return EnableResult{}, err
	}
	plaintext := s.waitForClaims
	if wasOn {
		plaintext = s.listPlaintext
	}
	volumes, err := plaintext()
	if err != nil {
		return EnableResult{}, err
	}
	if err := s.turnOn(&keyRec); err != nil {
		return EnableResult{}, err
	}
	var moved []MovedShareManager
	if s.moveShareManagers != nil {
		if moved, offServer, err = s.moveShareManagers(); err != nil {
			return EnableResult{}, err
		}
	}
	replaced := rec != nil && rec.Fingerprint != "" && rec.Fingerprint != keyRec.Fingerprint
	return EnableResult{Fingerprint: keyRec.Fingerprint, Exported: keyRec.Exported, Plaintext: volumes, WasOn: wasOn, KeyReplaced: replaced, OffServer: offServer, Moved: moved}, nil
}
