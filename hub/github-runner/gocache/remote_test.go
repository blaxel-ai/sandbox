package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type published struct {
	actionID string
	outputID string
	content  []byte
}

func publish(f *fakeCache, names ...string) []published {
	var index strings.Builder
	out := make([]published, 0, len(names))
	for _, name := range names {
		content := []byte("output of " + name)
		sum := sha256.Sum256(content)
		p := published{actionID: cacheID(name), outputID: hex.EncodeToString(sum[:]), content: content}
		f.setObject(testPrefix+"o/"+p.outputID, content)
		fmt.Fprintln(&index, journalRecord{actionID: p.actionID, entry: entry{outputID: p.outputID, size: int64(len(content)), time: time.Now()}})
		out = append(out, p)
	}
	setIndex(f, index.String())
	return out
}

func setIndex(f *fakeCache, index string) string {
	sum := sha256.Sum256([]byte(index))
	outputID := hex.EncodeToString(sum[:])
	f.setObject(testPrefix+"o/"+outputID, []byte(index))
	f.setObject(testPrefix+"a/"+indexActionID, fmt.Appendf(nil, "v1 %s %d %d", outputID, len(index), time.Now().UnixNano()))
	return outputID
}

func startTestCache(t *testing.T, s *store, f *fakeCache, budget int64) *cache {
	t.Helper()
	r := remoteFromEnv(f.getenv)
	if r == nil {
		t.Fatal("remote is off")
	}
	r.budget = budget
	r.start(s)
	t.Cleanup(r.close)
	return &cache{store: s, remote: r}
}

func waitForSeed(c *cache) {
	c.remote.workers.Wait()
}

func getAction(c *cache, id int64, actionID string) response {
	actionBytes, _ := hex.DecodeString(actionID)
	return c.get(request{ID: id, Command: "get", ActionID: actionBytes})
}

func outputKeys(outputs []published) map[string]bool {
	keys := map[string]bool{}
	for _, p := range outputs {
		keys["o/"+p.outputID] = true
	}
	return keys
}

func TestFreshStoreSeedsEveryIndexedOutput(t *testing.T) {
	logs := captureLogs(t)
	f := newFakeCache(t)
	outputs := publish(f, "first", "second", "third")
	s := newStore(t)
	c := startTestCache(t, s, f, maxSeedBytes)
	waitForSeed(c)

	for _, p := range outputs {
		data, err := os.ReadFile(s.objectPath(p.outputID))
		if err != nil || !bytes.Equal(data, p.content) {
			t.Fatalf("output %s is %q, %v", p.outputID, data, err)
		}
		info, err := os.Stat(s.entryPath(p.actionID))
		if err != nil {
			t.Fatalf("entry %s was not seeded: %v", p.actionID, err)
		}
		if age := time.Since(info.ModTime()); age < indexAge {
			t.Errorf("seeded entry looks used %v ago, a push would index it before any job used it", age.Round(time.Minute))
		}
	}
	if !s.seeded() {
		t.Fatal("the store is not marked seeded")
	}
	keys := outputKeys(outputs)
	for i, sign := range f.signRequests() {
		for _, key := range sign.Get {
			if i == 0 && key != "a/"+indexActionID || i > 1 && !keys[key] {
				t.Errorf("sign request %d asked for %s", i, key)
			}
		}
	}
	if !strings.Contains(readLogs(logs), "seeded=3 ") {
		t.Errorf("the seed summary is missing:\n%s", readLogs(logs))
	}
}

func TestGetFetchesAnIndexedActionAndMissesOthersWithoutAsking(t *testing.T) {
	f := newFakeCache(t)
	outputs := publish(f, "wanted", "unwanted")
	s := newStore(t)
	c := startTestCache(t, s, f, 0)
	waitForSeed(c)
	signsBefore, readsBefore := len(f.signRequests()), f.requestCount()

	res := getAction(c, 1, outputs[0].actionID)
	if res.Miss || res.DiskPath != s.objectPath(outputs[0].outputID) || res.Size != int64(len(outputs[0].content)) {
		t.Fatalf("got %+v, want a hit on the indexed action", res)
	}
	if info, _ := os.Stat(s.entryPath(outputs[0].actionID)); time.Since(info.ModTime()) > time.Minute {
		t.Error("an entry a job used is not marked used")
	}
	signs := f.signRequests()[signsBefore:]
	if len(signs) != 1 || fmt.Sprint(signs[0].Get) != "[o/"+outputs[0].outputID+"]" {
		t.Fatalf("sign requests are %+v, want only the output", signs)
	}
	if res := getAction(c, 2, cacheID("not indexed")); !res.Miss {
		t.Fatalf("got %+v, want a miss", res)
	}
	if n := len(f.signRequests()) - signsBefore; n != 1 {
		t.Fatalf("an action missing from the index was looked up: %d sign requests", n)
	}
	if n := f.requestCount() - readsBefore; n != 1 {
		t.Fatalf("storage got %d requests, want 1", n)
	}
	if exists(s.entryPath(outputs[1].actionID)) {
		t.Fatal("seeded beyond a zero budget")
	}
}

func TestNoIndexMeansOneRequestThenQuietMisses(t *testing.T) {
	f := newFakeCache(t)
	s := newStore(t)
	c := startTestCache(t, s, f, maxSeedBytes)
	for i := range 5 {
		if res := getAction(c, int64(i), cacheID(fmt.Sprint("cold ", i))); !res.Miss {
			t.Fatalf("got %+v, want a miss", res)
		}
	}
	waitForSeed(c)
	if n := len(f.signRequests()); n != 1 {
		t.Fatalf("%d sign requests, want 1 for the index", n)
	}
	if n := f.requestCount(); n != 1 {
		t.Fatalf("storage got %d requests, want 1", n)
	}
	if s.seeded() || c.remote.disabled.Load() {
		t.Fatal("a missing index marked the store seeded or turned the remote off")
	}
}

func TestSeededStoreNeverAsksTheRemote(t *testing.T) {
	f := newFakeCache(t)
	outputs := publish(f, "already here")
	s := newStore(t)
	if err := s.markSeeded(); err != nil {
		t.Fatal(err)
	}
	env := f.env()
	env["BLAXEL_GOCACHE_DIR"] = s.dir
	actionBytes, _ := hex.DecodeString(outputs[0].actionID)
	in := fmt.Sprintf("{\"ID\":1,\"Command\":\"get\",\"ActionID\":%q}\n{\"ID\":2,\"Command\":\"close\"}\n", base64.StdEncoding.EncodeToString(actionBytes))
	var out bytes.Buffer
	if code := serve(strings.NewReader(in), &out, func(name string) string { return env[name] }); code != 0 {
		t.Fatalf("serve exited %d", code)
	}
	if !strings.Contains(out.String(), `"ID":1,"Miss":true`) {
		t.Fatalf("want a miss, got:\n%s", out.String())
	}
	if n := len(f.signRequests()) + f.requestCount(); n != 0 {
		t.Fatalf("the cache got %d requests", n)
	}
}

func TestSeedRejectsAnOutputThatDoesNotMatchItsChecksum(t *testing.T) {
	captureLogs(t)
	f := newFakeCache(t)
	outputs := publish(f, "tampered")
	f.setObject(testPrefix+"o/"+outputs[0].outputID, []byte("tampered output"))
	s := newStore(t)
	c := startTestCache(t, s, f, maxSeedBytes)
	waitForSeed(c)
	if res := getAction(c, 7, outputs[0].actionID); !res.Miss || res.ID != 7 || res.DiskPath != "" {
		t.Fatalf("got %+v, want a miss", res)
	}
	for _, path := range []string{s.entryPath(outputs[0].actionID), s.objectPath(outputs[0].outputID)} {
		if exists(path) {
			t.Fatalf("%s was written", path)
		}
	}
	if leftovers, _ := filepath.Glob(filepath.Join(s.dir, ".tmp-*")); len(leftovers) > 0 {
		t.Fatalf("temp files left behind: %v", leftovers)
	}
}

func TestIndexSkipsMalformedLinesAndRepeats(t *testing.T) {
	captureLogs(t)
	f := newFakeCache(t)
	outputs := publish(f, "kept")
	line := journalRecord{actionID: outputs[0].actionID, entry: entry{outputID: outputs[0].outputID, size: int64(len(outputs[0].content)), time: time.Now()}}.String()
	traversal := "../../etc/passwd " + outputs[0].outputID + " 3 0"
	setIndex(f, "not a record\n"+traversal+"\n"+line+"\n"+line+"\n")
	c := startTestCache(t, newStore(t), f, maxSeedBytes)
	waitForSeed(c)
	if len(c.remote.order) != 1 || c.remote.order[0].actionID != outputs[0].actionID {
		t.Fatalf("index records are %+v, want the one valid record", c.remote.order)
	}
}

func TestSeedStopsAfterConsecutiveStorageErrors(t *testing.T) {
	captureLogs(t)
	f := newFakeCache(t)
	names := make([]string, 4*maxRemoteFetches)
	for i := range names {
		names[i] = fmt.Sprint("failing ", i)
	}
	keys := outputKeys(publish(f, names...))
	f.inject = func(_, key string, _ int) int {
		if keys[strings.TrimPrefix(key, testPrefix)] {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	s := newStore(t)
	c := startTestCache(t, s, f, maxSeedBytes)
	waitForSeed(c)
	if !c.remote.disabled.Load() || s.seeded() {
		t.Fatal("the seed kept going after storage kept failing")
	}
	if n := f.requestCount(); n >= len(names) {
		t.Fatalf("storage got %d requests for %d outputs", n, len(names))
	}
}

func TestSeedStopsWhenAccessIsRefused(t *testing.T) {
	logs := captureLogs(t)
	f := newFakeCache(t)
	keys := outputKeys(publish(f, "one", "two", "three"))
	f.signStatus = func(request signRequest) int {
		for _, key := range request.Get {
			if keys[key] {
				return http.StatusForbidden
			}
		}
		return 0
	}
	s := newStore(t)
	c := startTestCache(t, s, f, maxSeedBytes)
	waitForSeed(c)
	if !c.remote.disabled.Load() || s.seeded() {
		t.Fatal("the seed kept going after the cache refused access")
	}
	if !strings.Contains(readLogs(logs), "refused access") {
		t.Fatalf("the refusal was not logged:\n%s", readLogs(logs))
	}
}

func TestRemoteTurnsOffWhenTheCacheIsOff(t *testing.T) {
	logs := captureLogs(t)
	f := newFakeCache(t)
	f.signStatus = func(signRequest) int { return http.StatusNotFound }
	c := startTestCache(t, newStore(t), f, maxSeedBytes)
	for i := range 3 {
		getAction(c, int64(i), cacheID(fmt.Sprint("off ", i)))
	}
	if n := len(f.signRequests()); n != 1 {
		t.Fatalf("sign endpoint got %d requests, want 1", n)
	}
	if !strings.Contains(readLogs(logs), "remote cache disabled") {
		t.Fatal("turning the remote off was not logged")
	}
}

func TestSeedStaysWithinItsByteBudget(t *testing.T) {
	captureLogs(t)
	f := newFakeCache(t)
	outputs := publish(f, "a1", "a2", "a3", "a4")
	s := newStore(t)
	c := startTestCache(t, s, f, int64(len(outputs[0].content)+len(outputs[1].content)))
	waitForSeed(c)
	for i, p := range outputs {
		if got, want := exists(s.entryPath(p.actionID)), i < 2; got != want {
			t.Errorf("entry %d seeded = %v, want %v", i, got, want)
		}
	}
}

func TestSeedBatchesSignsWhileCallsAreInFlight(t *testing.T) {
	captureLogs(t)
	f := newFakeCache(t)
	names := make([]string, maxRemoteFetches)
	for i := range names {
		names[i] = fmt.Sprint("batched ", i)
	}
	keys := outputKeys(publish(f, names...))
	gate := make(chan struct{})
	var opened sync.Once
	open := func() { opened.Do(func() { close(gate) }) }
	defer open()
	isOutput := func(request signRequest) bool { return len(request.Get) > 0 && keys[request.Get[0]] }
	f.mu.Lock()
	f.signGate, f.holdSign = gate, isOutput
	f.mu.Unlock()
	c := startTestCache(t, newStore(t), f, maxSeedBytes)
	held := func() (calls, signed int) {
		for _, sign := range f.signRequests() {
			if isOutput(sign) {
				calls++
				signed += len(sign.Get)
			}
		}
		return calls, signed
	}
	queued := func() int {
		c.remote.signer.mu.Lock()
		defer c.remote.signer.mu.Unlock()
		return len(c.remote.signer.queue)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		calls, signed := held()
		if calls == maxSignCalls && signed+queued() == maxRemoteFetches {
			break
		}
		if calls > maxSignCalls || time.Now().After(deadline) {
			open()
			t.Fatalf("%d sign calls in flight with %d allowed, %d keys in them and %d queued", calls, maxSignCalls, signed, queued())
		}
		time.Sleep(time.Millisecond)
	}
	open()
	waitForSeed(c)
	if calls, signed := held(); calls != maxSignCalls+1 || signed != maxRemoteFetches {
		t.Fatalf("%d sign calls for %d keys, want the queued keys in one more call", calls, signed)
	}
}

func TestRemoteNeedsAURLAndAProxy(t *testing.T) {
	logs := captureLogs(t)
	f := newFakeCache(t)
	env := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}
	if remoteFromEnv(env(nil)) != nil {
		t.Fatal("remote enabled without BLAXEL_CACHE_URL")
	}
	if readLogs(logs) != "" {
		t.Fatalf("a runner without a cache logged:\n%s", readLogs(logs))
	}
	if remoteFromEnv(env(map[string]string{"BLAXEL_CACHE_URL": f.env()["BLAXEL_CACHE_URL"]})) != nil {
		t.Fatal("remote enabled without a proxy to sign through")
	}
	if remoteFromEnv(env(map[string]string{"BLAXEL_CACHE_URL": f.env()["BLAXEL_CACHE_URL"], "HTTPS_PROXY": f.proxy.URL})) == nil {
		t.Fatal("remote off although HTTPS_PROXY names the proxy")
	}
	withCA := f.env()
	withCA["BLAXEL_CACHE_CA"] = filepath.Join(t.TempDir(), "missing.pem")
	if remoteFromEnv(env(withCA)) != nil {
		t.Fatal("remote enabled with a CA bundle it cannot read")
	}
}
