package process

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
)

// Idempotent starts.
//
// A client whose POST /process timed out at the gateway cannot tell whether the
// command started. Looking it up by name does not tell it either: the request
// may still be on its way, and a process enters the table only once spawned.
// Retrying ran the command twice. With an idempotency key, the key is reserved
// under the manager lock before the spawn, and a retry with the same key gets
// the process the first request started (waiting for that spawn if it is still
// in flight) instead of a second one.
//
// A key is kept as long as its process record, which is never pruned, and is
// saved with it, so it outlives a sandbox-api restart.

// MaxIdempotencyKeyLength bounds a key; it is stored with the process record.
const MaxIdempotencyKeyLength = 255

var (
	// ErrIdempotencyKeyMismatch: the key was first used with another request.
	ErrIdempotencyKeyMismatch = errors.New("idempotency key was already used with a different command, working directory or name")
	// ErrIdempotencyKeyInterrupted: sandbox-api died while the first request
	// with this key was spawning its process, so whether the command started is
	// unknown. It is not started again.
	// ErrIdempotencyKeyEvicted: the process the key started left the table, a
	// newer process having taken its PID. It is not run again.
	ErrIdempotencyKeyEvicted = errors.New("the process first started with this idempotency key is no longer in the process table (a newer process took its PID); it is not run again")
	// ErrIdempotencyNotDurable: the key could not be saved, so a sandbox-api
	// restart could not honour it. Nothing was started; the request can be retried.
	ErrIdempotencyNotDurable     = errors.New("the idempotency key could not be saved; nothing was started")
	ErrIdempotencyKeyInterrupted = errors.New("the request first made with this idempotency key was interrupted by a sandbox-api restart while starting its process; it may or may not have started, so it is not run again")
)

// NameInUseError: a process with this name is running or being started.
type NameInUseError struct{ Name string }

func (e *NameInUseError) Error() string {
	return fmt.Sprintf("process with name '%s' already exists and is running", e.Name)
}

// ValidateIdempotencyKey checks a key's length and alphabet: printable ASCII
// without spaces, like the HTTP header it usually arrives in.
func ValidateIdempotencyKey(key string) error {
	if len(key) > MaxIdempotencyKeyLength {
		return fmt.Errorf("idempotency key is longer than %d characters", MaxIdempotencyKeyLength)
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return errors.New("idempotency key must be printable ASCII without spaces")
		}
	}
	return nil
}

// StartOptions are the parts of a start that are not the process' own
// configuration.
type StartOptions struct {
	// Callback is where the process' exit webhook is sent; zero means none.
	Callback ExitCallback
	// IdempotencyKey, when set, makes a repeated start return the first one's process.
	IdempotencyKey string
	// UniqueName refuses the start while a process with the same name is
	// running or being started. The check and the spawn are one atomic step.
	UniqueName bool
	// Replayed, when not nil, is set to whether the key matched an earlier start.
	Replayed *bool
}

// keyEntry is what an idempotency key maps to.
type keyEntry struct {
	fingerprint string
	proc        *ProcessInfo  // nil until the spawn succeeded
	ready       chan struct{} // closed once the spawn succeeded or failed
	interrupted bool
	evicted     bool
}

// idempotencyFingerprint identifies the request a key was first used with, so
// a key reused for another command is refused rather than silently answered.
func idempotencyFingerprint(command, workingDir, name string) string {
	sum := sha256.Sum256([]byte(command + "\x00" + workingDir + "\x00" + name))
	return hex.EncodeToString(sum[:])
}

// startReservation is a spawn's claim on its key and name, held until the
// process is in the table or the spawn has failed.
type startReservation struct {
	key, name   string
	entry       *keyEntry
	pendingFile string
}

// reserveStart resolves a start against earlier ones. It returns the process an
// earlier start with the same key made, or a reservation the caller must
// complete with commitStartLocked or abortStart.
func (pm *ProcessManager) reserveStart(opts StartOptions, name, fingerprint string) (*ProcessInfo, *startReservation, error) {
	if opts.IdempotencyKey == "" && !opts.UniqueName {
		return nil, nil, nil
	}
	for {
		pm.mu.Lock()
		if opts.IdempotencyKey != "" {
			if e := pm.keys[opts.IdempotencyKey]; e != nil {
				if e.fingerprint != fingerprint {
					pm.mu.Unlock()
					return nil, nil, ErrIdempotencyKeyMismatch
				}
				if e.interrupted {
					pm.mu.Unlock()
					return nil, nil, ErrIdempotencyKeyInterrupted
				}
				select {
				case <-e.ready:
					proc := e.proc
					evicted := e.evicted || proc == nil || pm.processes[proc.PID] != proc
					pm.mu.Unlock()
					if evicted {
						return nil, nil, ErrIdempotencyKeyEvicted
					}
					return proc, nil, nil
				default:
				}
				// The first request is spawning it right now. Wait, then look
				// again: if that spawn failed the key is free and this start runs.
				ready := e.ready
				pm.mu.Unlock()
				<-ready
				continue
			}
		}
		if opts.UniqueName && pm.nameInUseLocked(name) {
			pm.mu.Unlock()
			return nil, nil, &NameInUseError{Name: name}
		}
		r := &startReservation{key: opts.IdempotencyKey}
		if opts.IdempotencyKey != "" {
			r.entry = &keyEntry{fingerprint: fingerprint, ready: make(chan struct{})}
			pm.keys[opts.IdempotencyKey] = r.entry
		}
		if opts.UniqueName {
			r.name = name
			pm.startingNames[name]++
		}
		pm.mu.Unlock()
		return nil, r, nil
	}
}

// nameInUseLocked reports whether a process with this name runs or is being
// started. pm.mu must be held.
func (pm *ProcessManager) nameInUseLocked(name string) bool {
	if pm.startingNames[name] > 0 {
		return true
	}
	for _, p := range pm.processes {
		if p.Name == name && p.Status == StatusRunning {
			return true
		}
	}
	return false
}

// commitStartLocked publishes the spawned process to the key's waiters. pm.mu
// must be held, in the same section that puts the process in the table.
func (pm *ProcessManager) commitStartLocked(r *startReservation, proc *ProcessInfo) {
	if r == nil {
		return
	}
	if r.name != "" {
		pm.releaseNameLocked(r.name)
	}
	if r.entry != nil {
		r.entry.proc = proc
		close(r.entry.ready)
	}
}

// abortStart frees the key and name of a spawn that failed: a retry may run it.
func (pm *ProcessManager) abortStart(r *startReservation) {
	if r == nil {
		return
	}
	pm.mu.Lock()
	if r.name != "" {
		pm.releaseNameLocked(r.name)
	}
	if r.entry != nil {
		if pm.keys[r.key] == r.entry {
			delete(pm.keys, r.key)
		}
		close(r.entry.ready)
	}
	pm.mu.Unlock()
	removePending(r.pendingFile)
}

func (pm *ProcessManager) releaseNameLocked(name string) {
	if pm.startingNames[name]--; pm.startingNames[name] <= 0 {
		delete(pm.startingNames, name)
	}
}

// CheckStart reports, without reserving anything, whether a start would be
// refused for its name or key. The streaming handler uses it to answer with a
// status code before it commits to a 200; the start itself checks again.
func (pm *ProcessManager) CheckStart(opts StartOptions, command, workingDir, name string) error {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if opts.IdempotencyKey != "" {
		if e := pm.keys[opts.IdempotencyKey]; e != nil {
			if e.fingerprint != idempotencyFingerprint(command, workingDir, name) {
				return ErrIdempotencyKeyMismatch
			}
			if e.interrupted {
				return ErrIdempotencyKeyInterrupted
			}
			if e.evicted {
				return ErrIdempotencyKeyEvicted
			}
			// A replay: the name check does not apply to it.
			return nil
		}
	}
	if opts.UniqueName && name != "" && pm.nameInUseLocked(name) {
		return &NameInUseError{Name: name}
	}
	if opts.IdempotencyKey != "" {
		if err := pm.probeRecordStorage(); err != nil {
			return fmt.Errorf("%w: %v", ErrIdempotencyNotDurable, err)
		}
	}
	return nil
}

// pidIdentifierStride is above the largest PID Linux hands out (2^22), so an
// identifier pid+k*stride is numeric, like every process identifier, and is
// never an OS PID.
const pidIdentifierStride = 1 << 22

// aliasIdentifierLocked is the identifier of a process whose OS PID is still
// the identifier of a running process. pm.mu must be held.
func (pm *ProcessManager) aliasIdentifierLocked(osPid int) string {
	for k := 1; ; k++ {
		id := strconv.Itoa(osPid + k*pidIdentifierStride)
		if _, taken := pm.processes[id]; !taken {
			return id
		}
	}
}

// evictKeyLocked keeps the key of a process leaving the table, a newer one
// having taken its PID, without letting it resolve to that newer process.
// pm.mu must be held.
func (pm *ProcessManager) evictKeyLocked(old *ProcessInfo) {
	if old.IdempotencyKey == "" {
		return
	}
	if e := pm.keys[old.IdempotencyKey]; e != nil && e.proc == old {
		pm.keys[old.IdempotencyKey] = &keyEntry{fingerprint: e.fingerprint, ready: e.ready, evicted: true}
	}
}

// indexIdempotencyKeysLocked rebuilds the key index after LoadState. A pending
// reservation that no process claims was interrupted mid-spawn; the keys of
// evicted processes stay taken. pm.mu must be held.
func (pm *ProcessManager) indexIdempotencyKeysLocked(pending []pendingRecord, evicted []ProcessState) {
	closed := make(chan struct{})
	close(closed)
	for _, p := range pm.processes {
		if p.IdempotencyKey == "" {
			continue
		}
		if e := pm.keys[p.IdempotencyKey]; e != nil && e.proc != nil && e.proc.StartedAt.After(p.StartedAt) {
			continue
		}
		pm.keys[p.IdempotencyKey] = &keyEntry{fingerprint: p.idempotencyFingerprint, proc: p, ready: closed}
	}
	for _, st := range evicted {
		if _, ok := pm.keys[st.IdempotencyKey]; ok || st.IdempotencyKey == "" {
			continue
		}
		pm.keys[st.IdempotencyKey] = &keyEntry{fingerprint: st.IdempotencyFingerprint, ready: closed, evicted: true}
	}
	for _, rec := range pending {
		if _, ok := pm.keys[rec.IdempotencyKey]; ok {
			continue
		}
		pm.keys[rec.IdempotencyKey] = &keyEntry{fingerprint: rec.IdempotencyFingerprint, ready: closed, interrupted: true}
	}
}
