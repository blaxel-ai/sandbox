package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRemoteChecksumMismatchIsMissAndWritesNothing(t *testing.T) {
	served := []byte("tampered output")
	claimed := sha256.Sum256([]byte("original output"))
	outputID := hex.EncodeToString(claimed[:])
	actionID := strings.Repeat("ab", 32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bkt/pfx/a/" + actionID:
			fmt.Fprintf(w, "v1 %s %d %d", outputID, len(served), time.Now().UnixNano())
		case "/bkt/pfx/o/" + outputID:
			w.Write(served)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	s := newStore(t)
	c := newTestCache(t, s, server.URL)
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

func TestRemoteDisablesAfterConsecutiveErrors(t *testing.T) {
	captureLogs(t)
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	c := newTestCache(t, newStore(t), server.URL)
	for i := range 2 * maxRemoteFailures {
		if res := c.get(request{ID: int64(i), Command: "get", ActionID: actionBytes(i)}); !res.Miss {
			t.Fatalf("got %+v, want a miss", res)
		}
	}
	if got := requests.Load(); got != maxRemoteFailures {
		t.Fatalf("remote got %d requests, want %d", got, maxRemoteFailures)
	}
}

func TestRemoteAccessDeniedIsMissUntilTooManyInARow(t *testing.T) {
	captureLogs(t)
	content := []byte("output another runner pushed")
	sum := sha256.Sum256(content)
	outputID := hex.EncodeToString(sum[:])
	hitAction := cacheID("pushed action")
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/bkt/pfx/a/" + hitAction:
			fmt.Fprintf(w, "v1 %s %d %d", outputID, len(content), time.Now().UnixNano())
		case "/bkt/pfx/o/" + outputID:
			w.Write(content)
		default:
			http.Error(w, "AccessDenied", http.StatusForbidden)
		}
	}))
	defer server.Close()

	c := newTestCache(t, newStore(t), server.URL)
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
		t.Fatal("remote disabled although a 200 broke the run of denials")
	}
	deny(1)
	if !c.remote.disabled.Load() {
		t.Fatalf("remote still on after %d denials in a row", maxRemoteDenials)
	}
	before := requests.Load()
	deny(1)
	if requests.Load() != before {
		t.Fatal("disabled remote was still asked")
	}
}

func TestSignRequestMatchesAWSExample(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-9")
	creds := credentials{accessKeyID: "AKIAIOSFODNN7EXAMPLE", secretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	signRequest(req, creds, "us-east-1", emptyPayloadSHA256, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization\n got %s\nwant %s", got, want)
	}
}

func TestRemoteNeedsEveryRequiredVariable(t *testing.T) {
	env := remoteEnv("", "pfx/")
	required := []string{"BLAXEL_CACHE_BUCKET", "BLAXEL_CACHE_REGION", "BLAXEL_CACHE_PREFIX", "BLAXEL_CACHE_ACCESS_KEY_ID", "BLAXEL_CACHE_SECRET_ACCESS_KEY"}
	for _, missing := range required {
		without := func(key string) string {
			if key == missing {
				return ""
			}
			return env[key]
		}
		if remoteFromEnv(without) != nil {
			t.Fatalf("remote enabled without %s", missing)
		}
	}
	r := remoteFromEnv(func(key string) string { return env[key] })
	if r == nil || r.bucket.baseURL != "https://bkt.s3.us-east-1.amazonaws.com" {
		t.Fatal("default remote does not use the virtual-hosted S3 endpoint")
	}
}

func newTestCache(t *testing.T, s *store, endpoint string) *cache {
	t.Helper()
	env := remoteEnv(endpoint, "pfx/")
	return &cache{store: s, remote: remoteFromEnv(func(key string) string { return env[key] })}
}

func actionBytes(n int) []byte {
	sum := sha256.Sum256(fmt.Appendf(nil, "action %d", n))
	return sum[:]
}
