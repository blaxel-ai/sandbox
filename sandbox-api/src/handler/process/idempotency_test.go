package process

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// newDurableManager returns a manager that persists its records, with its log
// directory and state file in a fresh temporary directory.
func newDurableManager(t *testing.T) (*ProcessManager, string) {
	t.Helper()
	dir := t.TempDir()
	originalLogDir := ProcessLogDir
	ProcessLogDir = filepath.Join(dir, "logs")
	t.Cleanup(func() { ProcessLogDir = originalLogDir })
	t.Setenv("SANDBOX_STATE_FILE", filepath.Join(dir, "state.json"))
	pm := NewProcessManager()
	pm.persist = true
	return pm, dir
}

func startWithKey(pm *ProcessManager, key, command, workingDir, name string) (string, bool, error) {
	replayed := false
	pid, err := pm.StartProcessWithOptions(StartOptions{IdempotencyKey: key, Replayed: &replayed}, command, workingDir, name, nil, false, 0, false, 0, false, nil)
	return pid, replayed, err
}

func killAll(t *testing.T, pm *ProcessManager) {
	t.Cleanup(func() {
		for _, p := range pm.ListProcesses() {
			_ = pm.KillProcess(p.PID)
		}
	})
}

func TestIdempotencyKeyReturnsTheFirstProcess(t *testing.T) {
	pm, _ := newDurableManager(t)
	killAll(t, pm)

	first, replayed, err := startWithKey(pm, "key-1", "sleep 30", "", "")
	if err != nil || replayed {
		t.Fatalf("first start: pid %q replayed %v err %v", first, replayed, err)
	}
	second, replayed, err := startWithKey(pm, "key-1", "sleep 30", "", "")
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !replayed || second != first {
		t.Fatalf("retry got pid %q replayed %v, want %q replayed", second, replayed, first)
	}
	if n := len(pm.ListProcesses()); n != 1 {
		t.Fatalf("%d processes after a retry, want 1", n)
	}

	// A finished process still answers for its key: a retry after the command
	// ended must not run it again.
	done, _, err := startWithKey(pm, "key-2", "true", "", "once")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, pm, done)
	again, replayed, err := startWithKey(pm, "key-2", "true", "", "once")
	if err != nil || !replayed || again != done {
		t.Fatalf("retry of a finished start: pid %q replayed %v err %v, want %q", again, replayed, err, done)
	}
}

func TestIdempotencyKeyConcurrentRetriesRunOnce(t *testing.T) {
	pm, dir := newDurableManager(t)
	killAll(t, pm)
	marker := filepath.Join(dir, "runs")
	command := "echo run >> " + marker + "; sleep 2"

	const n = 16
	pids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pids[i], _, errs[i] = startWithKey(pm, "same", command, "", "")
		}()
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("start %d: %v", i, errs[i])
		}
		if pids[i] != pids[0] {
			t.Fatalf("start %d got pid %s, start 0 got %s", i, pids[i], pids[0])
		}
	}
	waitFinished(t, pm, pids[0])
	data, _ := os.ReadFile(marker)
	if runs := strings.Count(string(data), "run"); runs != 1 {
		t.Fatalf("the command ran %d times, want 1", runs)
	}
}

func TestIdempotencyKeyReusedForAnotherRequest(t *testing.T) {
	pm, _ := newDurableManager(t)
	killAll(t, pm)
	if _, _, err := startWithKey(pm, "k", "sleep 30", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ command, workingDir, name string }{
		{"sleep 31", "", ""},
		{"sleep 30", t.TempDir(), ""},
		{"sleep 30", "", "named"},
	} {
		if _, _, err := startWithKey(pm, "k", tc.command, tc.workingDir, tc.name); !errors.Is(err, ErrIdempotencyKeyMismatch) {
			t.Errorf("%+v: err %v, want ErrIdempotencyKeyMismatch", tc, err)
		}
	}
}

// A start that fails spawns nothing, so it must not hold the key: the retry
// of a request that failed is the request, and runs.
func TestIdempotencyKeyFreedWhenTheStartFails(t *testing.T) {
	pm, dir := newDurableManager(t)
	killAll(t, pm)
	workingDir := filepath.Join(dir, "wd")
	if err := os.WriteFile(workingDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := startWithKey(pm, "k", "true", workingDir, ""); err == nil {
		t.Fatal("start in a working directory that is a file succeeded")
	}
	if err := os.Remove(workingDir); err != nil {
		t.Fatal(err)
	}
	pid, replayed, err := startWithKey(pm, "k", "true", workingDir, "")
	if err != nil || replayed || pid == "" {
		t.Fatalf("retry after a failed start: pid %q replayed %v err %v", pid, replayed, err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(GetRecordDir(), pendingPrefix+"*")); len(leftovers) != 0 {
		t.Fatalf("key reservations left behind: %v", leftovers)
	}
}

func TestInvalidIdempotencyKey(t *testing.T) {
	pm, _ := newDurableManager(t)
	for _, key := range []string{"has space", "tab\t", strings.Repeat("k", MaxIdempotencyKeyLength+1), "é"} {
		if _, _, err := startWithKey(pm, key, "true", "", ""); err == nil {
			t.Errorf("key %q accepted", key)
		}
	}
}

// Two requests for the same name used to both pass the "is it running" check
// before either had spawned, and both ran.
func TestUniqueNameIsAtomic(t *testing.T) {
	pm, _ := newDurableManager(t)
	killAll(t, pm)

	const n = 16
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = pm.StartProcessWithOptions(StartOptions{UniqueName: true}, "sleep 30", "", "worker", nil, false, 0, false, 0, false, nil)
		}()
	}
	wg.Wait()
	started := 0
	for _, err := range errs {
		var inUse *NameInUseError
		switch {
		case err == nil:
			started++
		case errors.As(err, &inUse):
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if started != 1 {
		t.Fatalf("%d processes named worker started, want 1", started)
	}

	// Once it is over, the name is free again.
	_ = pm.KillProcess("worker")
	p, _ := pm.GetProcessByIdentifier("worker")
	waitFinished(t, pm, p.PID)
	if _, err := pm.StartProcessWithOptions(StartOptions{UniqueName: true}, "true", "", "worker", nil, false, 0, false, 0, false, nil); err != nil {
		t.Fatalf("reusing the name of a finished process: %v", err)
	}
}

// sandbox-api restarted (the guest OOM killer, a crash) used to come back with
// an empty table: every process started since answered 404.
func TestProcessTableSurvivesARestart(t *testing.T) {
	pm, _ := newDurableManager(t)
	// The restarted manager adopts the live process only where it can read
	// /proc; elsewhere it is restored as dead, and this kills it.
	killAll(t, pm)

	running, _, err := startWithKey(pm, "long", "sleep 30", "", "server")
	if err != nil {
		t.Fatal(err)
	}
	finished, _, err := startWithKey(pm, "short", "exit 3", "", "job")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, pm, finished)

	// A new manager stands for the restarted sandbox-api: nothing of the
	// first one's memory, only what it wrote.
	restarted := NewProcessManager()
	restarted.persist = true
	killAll(t, restarted)
	if err := restarted.LoadState(); err != nil {
		t.Fatalf("LoadState: %v", err)
	}

	server, ok := restarted.GetProcessByIdentifier("server")
	if !ok || server.PID != running {
		t.Fatalf("running process not restored (found %v)", ok)
	}
	adopts := runtime.GOOS == "linux"
	if adopts && server.Status != StatusRunning {
		t.Fatalf("running process restored as %s", server.Status)
	}
	job, ok := restarted.GetProcessByIdentifier(finished)
	if !ok {
		t.Fatal("finished process not restored")
	}
	if job.Status != StatusFailed || job.ExitCode != 3 {
		t.Fatalf("finished process restored as %s/%d, want failed/3", job.Status, job.ExitCode)
	}

	// Its key came back with it: a retry after the restart runs nothing.
	pid, replayed, err := startWithKey(restarted, "long", "sleep 30", "", "server")
	if err != nil || !replayed || pid != running {
		t.Fatalf("retry after restart: pid %q replayed %v err %v, want %q", pid, replayed, err, running)
	}
	// And the name it holds is still taken.
	if !adopts {
		return
	}
	if _, err := restarted.StartProcessWithOptions(StartOptions{UniqueName: true}, "sleep 1", "", "server", nil, false, 0, false, 0, false, nil); err == nil {
		t.Fatal("a second process named server started after the restart")
	}
}

// A record written by every start makes the state file of the last upgrade
// stale; it must not bring back what the records say has finished.
func TestRecordsWinOverAnOlderStateFile(t *testing.T) {
	pm, _ := newDurableManager(t)
	killAll(t, pm)
	pid, _, err := startWithKey(pm, "", "sleep 30", "", "svc")
	if err != nil {
		t.Fatal(err)
	}
	if err := pm.SaveState(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := pm.KillProcess(pid); err != nil {
		t.Fatal(err)
	}
	waitFinished(t, pm, pid)

	restarted := NewProcessManager()
	restarted.persist = true
	if err := restarted.LoadState(); err != nil {
		t.Fatal(err)
	}
	p, ok := restarted.GetProcessByIdentifier(pid)
	if !ok || p.Status != StatusKilled {
		t.Fatalf("restored %v with status %v, want killed", ok, p)
	}
}

// sandbox-api dying between writing the reservation and the spawn's record
// leaves the outcome unknown; the retry is refused rather than run again.
func TestInterruptedReservationIsRefused(t *testing.T) {
	pm, _ := newDurableManager(t)
	dir, err := ensureRecordDir()
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := idempotencyFingerprint("train.sh", "", "")
	if err := writeRecordFile(dir, pendingFileName("x"), pendingRecord{IdempotencyKey: "cut", IdempotencyFingerprint: fingerprint, ReservedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := pm.LoadState(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := startWithKey(pm, "cut", "train.sh", "", ""); !errors.Is(err, ErrIdempotencyKeyInterrupted) {
		t.Fatalf("err %v, want ErrIdempotencyKeyInterrupted", err)
	}
}

func waitFinished(t *testing.T, pm *ProcessManager, pid string) {
	t.Helper()
	_, finished, ok := pm.FinishedChannel(pid)
	if !ok {
		t.Fatalf("process %s not found", pid)
	}
	select {
	case <-finished:
	case <-time.After(15 * time.Second):
		t.Fatalf("process %s did not finish", pid)
	}
}

// A key that cannot be saved promises nothing across a restart, so the start
// is refused before anything runs. Without a key, a start still runs.
func TestKeyedStartRefusedWhenItCannotBeSaved(t *testing.T) {
	pm, dir := newDurableManager(t)
	killAll(t, pm)
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDBOX_STATE_FILE", filepath.Join(blocker, "state.json"))
	marker := filepath.Join(dir, "ran")

	if _, _, err := startWithKey(pm, "k", "touch "+marker, "", ""); !errors.Is(err, ErrIdempotencyNotDurable) {
		t.Fatalf("err %v, want ErrIdempotencyNotDurable", err)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the command ran although its key could not be saved")
	}
	if n := len(pm.ListProcesses()); n != 0 {
		t.Fatalf("%d processes in the table, want 0", n)
	}
	// The key is free: once storage works again, the same request runs.
	t.Setenv("SANDBOX_STATE_FILE", filepath.Join(dir, "state.json"))
	if _, replayed, err := startWithKey(pm, "k", "touch "+marker, "", ""); err != nil || replayed {
		t.Fatalf("retry: replayed %v err %v", replayed, err)
	}

	t.Setenv("SANDBOX_STATE_FILE", filepath.Join(blocker, "state.json"))
	if _, _, err := startWithKey(pm, "", "true", "", ""); err != nil {
		t.Fatalf("unkeyed start: %v", err)
	}
}

// The OS reuses PIDs. A key must not resolve to the newer process that took
// its process's PID, in memory or after a restart.
func TestKeyOfAProcessWhosePIDWasReused(t *testing.T) {
	pm, _ := newDurableManager(t)
	killAll(t, pm)
	pid, _, err := startWithKey(pm, "report", "true", "", "report")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, pm, pid)

	// What a new start under the same OS PID does to the table.
	pm.mu.Lock()
	old := pm.processes[pid]
	newer := &ProcessInfo{PID: pid, Name: "worker", Command: "sleep 30", Status: StatusCompleted,
		StartedAt: time.Now(), recordID: newRecordID(), createdAt: time.Now(),
		Done: make(chan struct{}), Finished: make(chan struct{}), TailDone: make(chan struct{})}
	pm.evictKeyLocked(old)
	pm.processes[pid] = newer
	pm.mu.Unlock()
	if err := pm.persistProcess(newer); err != nil {
		t.Fatal(err)
	}

	if _, _, err := startWithKey(pm, "report", "true", "", "report"); !errors.Is(err, ErrIdempotencyKeyEvicted) {
		t.Fatalf("in memory: err %v, want ErrIdempotencyKeyEvicted", err)
	}

	// Both records survive, under their own names; after a restart the newer
	// process owns the PID and the key is still not run again.
	restarted := NewProcessManager()
	restarted.persist = true
	if err := restarted.LoadState(); err != nil {
		t.Fatal(err)
	}
	if p, ok := restarted.GetProcessByIdentifier(pid); !ok || p.Name != "worker" {
		t.Fatalf("PID %s restored as %+v, want the worker", pid, p)
	}
	if _, _, err := startWithKey(restarted, "report", "true", "", "report"); !errors.Is(err, ErrIdempotencyKeyEvicted) {
		t.Fatalf("after restart: err %v, want ErrIdempotencyKeyEvicted", err)
	}
}

// A shell that execs its last command changes its command line but not its
// PID; the kernel start time still identifies it, and tells a reused PID apart.
func TestSameProcessByStartTime(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc")
	}
	pm, _ := newDurableManager(t)
	killAll(t, pm)
	pid, err := pm.StartProcessWithOptions(StartOptions{}, `W=/bin/sleep; exec "$W" 30`, "", "", nil, false, 0, false, 0, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := pm.processByPID(pid)
	pm.mu.RLock()
	st := processStateLocked(p, false)
	pm.mu.RUnlock()
	if st.ProcessStartTicks == 0 {
		t.Fatal("start time not recorded")
	}
	time.Sleep(200 * time.Millisecond) // let the shell exec
	if !sameProcess(p.ProcessPid, st) {
		t.Fatal("the exec'd process was not recognised as the same process")
	}
	st.ProcessStartTicks++
	if sameProcess(p.ProcessPid, st) {
		t.Fatal("a different start time was taken for the same process")
	}
}

// A restarted sandbox-api is not the parent of the processes it adopts, so it
// cannot learn how they exited. That is reported as unknown, not as success.
func TestAdoptedProcessWithUnknownExitIsNotASuccess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("adoption needs /proc")
	}
	pm, dir := newDurableManager(t)
	// A grandchild: this test process cannot wait for it, as a restarted
	// sandbox-api cannot wait for what the previous one started.
	pidFile := filepath.Join(dir, "pid")
	if err := exec.Command("sh", "-c", "sleep 2 >/dev/null 2>&1 & echo $! > "+pidFile).Run(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	osPid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	dirRec, err := ensureRecordDir()
	if err != nil {
		t.Fatal(err)
	}
	st := ProcessState{PID: strconv.Itoa(osPid), Name: "orphan", Command: "sleep 2", ProcessPid: osPid,
		StartedAt: time.Now(), Status: StatusRunning, RecordID: "orphan", ProcessStartTicks: processStartTicks(osPid)}
	if err := writeRecordFile(dirRec, recordFileName("orphan"), processRecord{ProcessState: st, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := pm.LoadState(); err != nil {
		t.Fatal(err)
	}
	p, ok := pm.GetProcessByIdentifier("orphan")
	if !ok || p.Status != StatusRunning {
		t.Fatalf("not adopted: %v %+v", ok, p)
	}
	waitFinished(t, pm, st.PID)
	p, _ = pm.GetProcessByIdentifier("orphan")
	if p.Status != StatusFailed || p.ExitCode != -1 {
		t.Fatalf("adopted process ended as %s/%d, want failed/-1", p.Status, p.ExitCode)
	}
}

// Ports are waited for on the current run's OS PID, which a restart changes.
func TestCurrentOSPidFollowsRestarts(t *testing.T) {
	pm, dir := newDurableManager(t)
	killAll(t, pm)
	marker := filepath.Join(dir, "once")
	cmd := `if [ ! -f "` + marker + `" ]; then touch "` + marker + `"; exit 1; fi; sleep 30`
	pid, err := pm.StartProcessWithOptions(StartOptions{}, cmd, "", "", nil, true, 3, false, 0, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if p := pm.processByPID(pid); p != nil {
			pm.mu.RLock()
			restarted := p.RestartCount > 0 && p.Status == StatusRunning
			pm.mu.RUnlock()
			if restarted {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := pm.currentOSPid(pid); strconv.Itoa(got) == pid || got <= 0 {
		t.Fatalf("currentOSPid = %d after a restart, want the new run's PID, not %s", got, pid)
	}
}

// A final record that cannot be written must not hold the process's end, or
// its webhook, back for longer than a few short retries.
func TestFinishWithoutStorageStillFinishes(t *testing.T) {
	pm, dir := newDurableManager(t)
	killAll(t, pm)
	pid, err := pm.StartProcessWithOptions(StartOptions{}, "sleep 0.3", "", "", nil, false, 0, false, 0, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDBOX_STATE_FILE", filepath.Join(blocker, "state.json"))
	start := time.Now()
	waitFinished(t, pm, pid)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("finishing took %s without storage", took)
	}
}

// A running process keeps its identifier when the OS hands its PID to a new
// one: the newcomer gets a numeric identifier no OS PID can take.
func TestAliasIdentifierForAPIDStillInUse(t *testing.T) {
	pm := NewProcessManager()
	pm.processes["100"] = &ProcessInfo{PID: "100", Status: StatusRunning}
	pm.processes[strconv.Itoa(100+pidIdentifierStride)] = &ProcessInfo{Status: StatusRunning}
	got := pm.aliasIdentifierLocked(100)
	if want := strconv.Itoa(100 + 2*pidIdentifierStride); got != want {
		t.Fatalf("alias = %s, want %s", got, want)
	}
}

// Probes run concurrently (streamed starts check under the read lock): one
// must not remove another's file and report usable storage as unusable.
func TestConcurrentStorageProbesSucceed(t *testing.T) {
	pm, _ := newDurableManager(t)
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- pm.probeRecordStorage()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
	}
	entries, err := os.ReadDir(GetRecordDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("probes left %d files behind", len(entries))
	}
}
