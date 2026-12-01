package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRemoteChecksumMismatchIsMissAndWritesNothing(t *testing.T) {
	served := []byte("tampered output")
	claimed := sha256.Sum256([]byte("original output"))
	outputID := hex.EncodeToString(claimed[:])
	actionID := strings.Repeat("ab", 32)
	f := newFakeCache(t)
	f.setObject(testPrefix+"a/"+actionID, fmt.Appendf(nil, "v1 %s %d %d", outputID, len(served), time.Now().UnixNano()))
	f.setObject(testPrefix+"o/"+outputID, served)

	s := newStore(t)
	c := newTestCache(t, s, f)
	actionBytes, _ := hex.DecodeString(actionID)
	res := c.get(request{ID: 7, Command: "get", ActionID: actionBytes})
	if !res.Miss || res.ID != 7 || res.DiskPath != "" {
		t.Fatalf("got %+v, want a miss", res)
	}
	for _, path := range []string{s.entryPath(actionID), s.objectPath(outputID)} {
		if exists(path) {
			t.Fatalf("%s was written", path)
		}
	}
	if leftovers, _ := filepath.Glob(filepath.Join(s.dir, ".tmp-*")); len(leftovers) > 0 {
		t.Fatalf("temp files left behind: %v", leftovers)
	}
}

func TestRemoteHitSignsThroughTheProxyAndReadsStorageDirectly(t *testing.T) {
	content := []byte("output another runner pushed")
	sum := sha256.Sum256(content)
	outputID := hex.EncodeToString(sum[:])
	actionID := cacheID("pushed action")
	f := newFakeCache(t)
	f.setObject(testPrefix+"a/"+actionID, fmt.Appendf(nil, "v1 %s %d %d", outputID, len(content), time.Now().UnixNano()))
	f.setObject(testPrefix+"o/"+outputID, content)

	s := newStore(t)
	c := newTestCache(t, s, f)
	actionBytes, _ := hex.DecodeString(actionID)
	res := c.get(request{ID: 1, Command: "get", ActionID: actionBytes})
	if res.Miss || res.DiskPath == "" {
		t.Fatalf("got %+v, want a hit", res)
	}
	signs := f.signRequests()
	if len(signs) != 2 || fmt.Sprint(signs[0].Get) != "[a/"+actionID+"]" || fmt.Sprint(signs[1].Get) != "[o/"+outputID+"]" {
		t.Fatalf("sign requests are %+v, want the entry then the object", signs)
	}
	if n := f.requestCount(); n != 2 {
		t.Fatalf("storage got %d requests, want 2", n)
	}
}

func TestRemoteMissingKeysAreMissesNotDenials(t *testing.T) {
	captureLogs(t)
	f := newFakeCache(t)
	c := newTestCache(t, newStore(t), f)
	for i := range 2 * maxRemoteDenials {
		if res := c.get(request{ID: int64(i), Command: "get", ActionID: actionBytes(i)}); !res.Miss {
			t.Fatalf("got %+v, want a miss", res)
		}
	}
	if c.remote.disabled.Load() {
		t.Fatal("remote disabled by misses on a cold cache")
	}
	if n := f.requestCount(); n != 2*maxRemoteDenials {
		t.Fatalf("storage got %d requests, want %d", n, 2*maxRemoteDenials)
	}
}

func TestRemoteDisablesAfterConsecutiveStorageErrors(t *testing.T) {
	captureLogs(t)
	f := newFakeCache(t)
	f.inject = func(string, string, int) int { return http.StatusServiceUnavailable }
	c := newTestCache(t, newStore(t), f)
	for i := range 2 * maxRemoteFailures {
		if res := c.get(request{ID: int64(i), Command: "get", ActionID: actionBytes(i)}); !res.Miss {
			t.Fatalf("got %+v, want a miss", res)
		}
	}
	if got := f.requestCount(); got != maxRemoteFailures {
		t.Fatalf("storage got %d requests, want %d", got, maxRemoteFailures)
	}
}

func TestRemoteDisablesWhenSigningKeepsFailing(t *testing.T) {
	captureLogs(t)
	fastRetries(t)
	f := newFakeCache(t)
	f.signStatus = func(signRequest) int { return http.StatusBadGateway }
	c := newTestCache(t, newStore(t), f)
	for i := range 2 * maxRemoteFailures {
		if res := c.get(request{ID: int64(i), Command: "get", ActionID: actionBytes(i)}); !res.Miss {
			t.Fatalf("got %+v, want a miss", res)
		}
	}
	if got, want := len(f.signRequests()), maxRemoteFailures*(1+signRetries); got != want {
		t.Fatalf("sign endpoint got %d requests, want %d", got, want)
	}
	if n := f.requestCount(); n != 0 {
		t.Fatalf("storage got %d requests without a signed URL", n)
	}
}

func TestRemoteTurnsOffWhenTheCacheIsOff(t *testing.T) {
	logs := captureLogs(t)
	f := newFakeCache(t)
	f.signStatus = func(signRequest) int { return http.StatusNotFound }
	c := newTestCache(t, newStore(t), f)
	for i := range 3 {
		c.get(request{ID: int64(i), Command: "get", ActionID: actionBytes(i)})
	}
	if n := len(f.signRequests()); n != 1 {
		t.Fatalf("sign endpoint got %d requests, want 1", n)
	}
	if !strings.Contains(readLogs(logs), "remote cache disabled") {
		t.Fatal("turning the remote off was not logged")
	}
}

func TestRemoteAccessDeniedIsMissUntilTooManyInARow(t *testing.T) {
	captureLogs(t)
	content := []byte("output another runner pushed")
	sum := sha256.Sum256(content)
	outputID := hex.EncodeToString(sum[:])
	hitAction := cacheID("pushed action")
	f := newFakeCache(t)
	f.setObject(testPrefix+"a/"+hitAction, fmt.Appendf(nil, "v1 %s %d %d", outputID, len(content), time.Now().UnixNano()))
	f.setObject(testPrefix+"o/"+outputID, content)
	f.signStatus = func(request signRequest) int {
		for _, key := range request.Get {
			if key != "a/"+hitAction && key != "o/"+outputID {
				return http.StatusForbidden
			}
		}
		return 0
	}

	c := newTestCache(t, newStore(t), f)
	next := 0
	deny := func(n int) {
		for range n {
			next++
			if res := c.get(request{ID: int64(next), Command: "get", ActionID: actionBytes(next)}); !res.Miss {
				t.Fatalf("got %+v, want a miss", res)
			}
		}
	}
	deny(maxRemoteDenials - 1)
	hitBytes, _ := hex.DecodeString(hitAction)
	if res := c.get(request{ID: 0, Command: "get", ActionID: hitBytes}); res.Miss {
		t.Fatal("pushed action missed after access denied answers")
	}
	deny(maxRemoteDenials - 1)
	if c.remote.disabled.Load() {
		t.Fatal("remote disabled although a hit broke the run of denials")
	}
	deny(1)
	if !c.remote.disabled.Load() {
		t.Fatalf("remote still on after %d denials in a row", maxRemoteDenials)
	}
	before := len(f.signRequests())
	deny(1)
	if len(f.signRequests()) != before {
		t.Fatal("disabled remote was still asked")
	}
}

func TestRemoteBatchesSignsWhileCallsAreInFlight(t *testing.T) {
	f := newFakeCache(t)
	gate := make(chan struct{})
	f.signGate = gate
	c := newTestCache(t, newStore(t), f)
	var wg sync.WaitGroup
	for i := range maxRemoteFetches {
		wg.Go(func() {
			if res := c.get(request{ID: int64(i), Command: "get", ActionID: actionBytes(i)}); !res.Miss {
				t.Errorf("got %+v, want a miss", res)
			}
		})
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		c.remote.signer.mu.Lock()
		queued := len(c.remote.signer.queue)
		c.remote.signer.mu.Unlock()
		if queued == maxRemoteFetches-maxSignCalls && len(f.signRequests()) == maxSignCalls {
			break
		}
		if time.Now().After(deadline) {
			close(gate)
			t.Fatalf("%d keys queued and %d sign calls, want %d and %d", queued, len(f.signRequests()), maxRemoteFetches-maxSignCalls, maxSignCalls)
		}
		time.Sleep(time.Millisecond)
	}
	close(gate)
	wg.Wait()
	signs := f.signRequests()
	if len(signs) != maxSignCalls+1 || len(signs[maxSignCalls].Get) != maxRemoteFetches-maxSignCalls {
		t.Fatalf("got %d sign calls, the last for %d keys, want %d calls with the rest in one batch", len(signs), len(signs[len(signs)-1].Get), maxSignCalls+1)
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

func newTestCache(t *testing.T, s *store, f *fakeCache) *cache {
	t.Helper()
	r := remoteFromEnv(f.getenv)
	if r == nil {
		t.Fatal("remote is off")
	}
	return &cache{store: s, remote: r}
}

func actionBytes(n int) []byte {
	sum := sha256.Sum256(fmt.Appendf(nil, "action %d", n))
	return sum[:]
}
