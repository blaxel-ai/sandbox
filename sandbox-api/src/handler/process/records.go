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

	// legacyRecordIDPrefix stands for the identity of a state-file entry
	// written before records had one.
	legacyRecordIDPrefix = "pid:"
	recordSuffix         = ".json"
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

// recordFileName names a process' record by its own identity, not its PID: the
// OS reuses PIDs, and the record of the earlier process (and its key) must
// survive the later one.
func recordFileName(recordID string) string {
	return recordPrefix + logFileName(recordID) + recordSuffix
}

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
func (pm *ProcessManager) persistProcess(p *ProcessInfo) error {
	if !pm.persist || p == nil {
		return nil
	}
	pm.recordMu.Lock()
	defer pm.recordMu.Unlock()

	pm.mu.RLock()
	state := processStateLocked(p, false)
	pm.mu.RUnlock()
	dir, err := ensureRecordDir()
	if err == nil {
		err = writeRecordFile(dir, recordFileName(state.RecordID), processRecord{ProcessState: state, UpdatedAt: time.Now()})
	}
	if err != nil {
		logrus.WithError(err).WithField("pid", p.PID).Warn("Failed to persist the process record; a sandbox-api restart would lose it")
	}
	return err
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
		_ = pm.persistProcess(p)
	}
}

// writePending records a key reservation before the spawn. It reports the file
// to remove once the process' record is written, "" when persistence is off.
func (pm *ProcessManager) writePending(token string, rec pendingRecord) (string, error) {
	if !pm.persist || rec.IdempotencyKey == "" {
		return "", nil
	}
	dir, err := ensureRecordDir()
	if err != nil {
		return "", err
	}
	name := pendingFileName(token)
	if err := writeRecordFile(dir, name, rec); err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// probeRecordStorage checks that a record can be written now, so a caller
// that must answer before the start (a streamed response, committed as a 200
// first) can report storage it cannot use. The start writes again, and fails
// on its own if storage breaks in between. Each probe writes its own file:
// concurrent probes sharing one name would remove each other's.
func (pm *ProcessManager) probeRecordStorage() error {
	if !pm.persist {
		return nil
	}
	dir, err := ensureRecordDir()
	if err != nil {
		return err
	}
	probe, err := os.CreateTemp(dir, ".probe-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(probe.Name())
	_, err = probe.Write([]byte("{}"))
	if closeErr := probe.Close(); err == nil {
		err = closeErr
	}
	return err
}

func removePending(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}

// readRecords reads every process record and pending key reservation.
// Unreadable files are skipped: one bad record must not lose the others.
func (pm *ProcessManager) readRecords() ([]processRecord, []pendingRecord) {
	var records []processRecord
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
			records = append(records, rec)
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

// mergeProcessStates rebuilds the process table from the state file and the
// records. The same process may appear in both: the newer copy wins. Distinct
// processes may share a PID, reused by the OS: the one created last owns it,
// and the others are returned as evicted, so their keys are kept but answer
// for no other process.
func mergeProcessStates(snapshot ManagerState, records []processRecord) (map[string]ProcessState, []ProcessState) {
	idOf := func(st ProcessState) string {
		if st.RecordID != "" {
			return st.RecordID
		}
		return legacyRecordIDPrefix + st.PID
	}
	byID := make(map[string]ProcessState, len(snapshot.Processes)+len(records))
	for _, st := range snapshot.Processes {
		byID[idOf(st)] = st
	}
	for _, rec := range records {
		id := idOf(rec.ProcessState)
		if _, ok := byID[id]; !ok || !rec.UpdatedAt.Before(snapshot.SavedAt) {
			byID[id] = rec.ProcessState
		}
	}
	created := func(st ProcessState) time.Time {
		if !st.CreatedAt.IsZero() {
			return st.CreatedAt
		}
		return st.StartedAt
	}
	// newer reports whether a should own the PID over b. On a tie (a state
	// file written before records carried an identity, and the record the
	// next start wrote for the same process) the record is the newer copy.
	newer := func(a, b ProcessState) bool {
		ca, cb := created(a), created(b)
		if !ca.Equal(cb) {
			return ca.After(cb)
		}
		return a.RecordID != "" && b.RecordID == ""
	}
	merged := make(map[string]ProcessState, len(byID))
	var evicted []ProcessState
	for _, st := range byID {
		cur, ok := merged[st.PID]
		switch {
		case !ok:
			merged[st.PID] = st
		case newer(st, cur):
			evicted = append(evicted, cur)
			merged[st.PID] = st
		default:
			evicted = append(evicted, st)
		}
	}
	return merged, evicted
}
