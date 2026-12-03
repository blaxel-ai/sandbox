package process

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
)

// Durable process records.
//
// The state file is written only on upgrade and around an archive, so a
// sandbox-api that is killed (the guest OOM killer, a crash) used to come back
// with an empty process table, or with the table of its last upgrade: every
// process started since answered 404, while it was still running. Each process
// now has its own small record, rewritten on every start, restart, stop request
// and final exit, and LoadState reads them back.
//
// One file per process rather than the whole table: a sandbox running an RL
// rollout starts thousands of commands, and rewriting the table on each of them
// would cost O(n) per start. A record is about a kilobyte (no log tails: they
// are read back from the log files) on the tmpfs root.

const (
	recordPrefix  = "p-"
	pendingPrefix = "k-"
	recordSuffix  = ".json"
)

// processRecord is ProcessState plus the time it was written, so LoadState can
// tell it apart from an older state file.
type processRecord struct {
	ProcessState
	UpdatedAt time.Time `json:"updatedAt"`
}

// pendingRecord is an idempotency key reserved for a process being spawned. It
// is written before the spawn and removed once the process' own record exists.
// Found at startup, it means sandbox-api died between the two: the command may
// or may not have started, so the key is refused rather than run again.
type pendingRecord struct {
	IdempotencyKey         string    `json:"idempotencyKey"`
	IdempotencyFingerprint string    `json:"idempotencyFingerprint"`
	Name                   string    `json:"name"`
	ReservedAt             time.Time `json:"reservedAt"`
}

// GetRecordDir is where the per-process records live: next to the state file,
// so a test or deployment that moves one moves both. Under /tmp, which an
// archive never carries.
func GetRecordDir() string {
	return GetStateFilePath() + ".d"
}

// ensureRecordDir creates the record directory, and refuses one this process
// does not own outright: the default lives in /tmp, where another user could
// have created it first, and records carry callback secrets and environments.
func ensureRecordDir() (string, error) {
	dir := GetRecordDir()
	if err := os.MkdirAll(filepath.Dir(dir), 0755); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("process record path %s is not a directory", dir)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return "", fmt.Errorf("process record directory %s is owned by uid %d, not %d", dir, st.Uid, os.Getuid())
	}
	if info.Mode().Perm() != 0700 {
		if err := os.Chmod(dir, 0700); err != nil {
			return "", err
		}
	}
	return dir, nil
}

func recordFileName(pid string) string { return recordPrefix + logFileName(pid) + recordSuffix }

func pendingFileName(token string) string { return pendingPrefix + logFileName(token) + recordSuffix }

// writeRecordFile replaces dir/name atomically with v. No fsync: the root is a
// tmpfs, and what this protects against is sandbox-api dying, not the guest.
func writeRecordFile(dir, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+name+".*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, name))
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// persistProcess writes p's record. It must be called without pm.mu held. The
// record lock serializes writers, and the state is read inside it, so whichever
// write lands last carries the latest state.
func (pm *ProcessManager) persistProcess(p *ProcessInfo) {
	if !pm.persist || p == nil {
		return
	}
	pm.recordMu.Lock()
	defer pm.recordMu.Unlock()

	pm.mu.RLock()
	current := pm.processes[p.PID] == p
	state := processStateLocked(p, false)
	pm.mu.RUnlock()
	if !current {
		// The PID was reused by a newer process, whose record this would clobber.
		return
	}
	dir, err := ensureRecordDir()
	if err == nil {
		err = writeRecordFile(dir, recordFileName(p.PID), processRecord{ProcessState: state, UpdatedAt: time.Now()})
	}
	if err != nil {
		logrus.WithError(err).WithField("pid", p.PID).Warn("Failed to persist the process record; a sandbox-api restart would lose it")
	}
}

// persistAll writes the record of every process, after LoadState rebuilt the
// table from older sources.
func (pm *ProcessManager) persistAll() {
	if !pm.persist {
		return
	}
	pm.mu.RLock()
	all := make([]*ProcessInfo, 0, len(pm.processes))
	for _, p := range pm.processes {
		all = append(all, p)
	}
	pm.mu.RUnlock()
	for _, p := range all {
		pm.persistProcess(p)
	}
}

// writePending records a key reservation before the spawn. It reports the file
// to remove once the process' record is written, or "" when nothing was written.
func (pm *ProcessManager) writePending(token string, rec pendingRecord) string {
	if !pm.persist || rec.IdempotencyKey == "" {
		return ""
	}
	dir, err := ensureRecordDir()
	if err == nil {
		name := pendingFileName(token)
		if err = writeRecordFile(dir, name, rec); err == nil {
			return filepath.Join(dir, name)
		}
	}
	logrus.WithError(err).Warn("Failed to persist an idempotency key reservation; a sandbox-api restart during the spawn could run the command again")
	return ""
}

func removePending(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}

// readRecords reads every process record and pending key reservation.
// Unreadable files are skipped: one bad record must not lose the others.
func (pm *ProcessManager) readRecords() (map[string]processRecord, []pendingRecord) {
	records := map[string]processRecord{}
	var pending []pendingRecord
	if !pm.persist {
		return records, nil
	}
	dir := GetRecordDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			logrus.WithError(err).Warn("LoadState: failed to read the process record directory")
		}
		return records, nil
	}
	if _, err := ensureRecordDir(); err != nil {
		logrus.WithError(err).Warn("LoadState: ignoring a process record directory this process does not own")
		return records, nil
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasSuffix(name, recordSuffix) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			logrus.WithError(err).WithField("file", name).Warn("LoadState: skipping an unreadable process record")
			continue
		}
		switch {
		case strings.HasPrefix(name, recordPrefix):
			var rec processRecord
			if err := json.Unmarshal(data, &rec); err != nil || rec.PID == "" {
				logrus.WithError(err).WithField("file", name).Warn("LoadState: skipping a malformed process record")
				continue
			}
			records[rec.PID] = rec
		case strings.HasPrefix(name, pendingPrefix):
			var rec pendingRecord
			if err := json.Unmarshal(data, &rec); err != nil || rec.IdempotencyKey == "" {
				continue
			}
			pending = append(pending, rec)
		}
	}
	return records, pending
}
