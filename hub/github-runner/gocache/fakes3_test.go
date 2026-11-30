package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testAccessKeyID     = "AKIDEXAMPLE"
	testSecretAccessKey = "test-secret-access-key"
	testSessionToken    = "test-session-token"
)

type fakeS3 struct {
	*httptest.Server
	t             *testing.T
	bucket        string
	missingStatus int
	mu            sync.Mutex
	objects       map[string][]byte
	attempts      map[string]int
	puts          []string
	requests      int
	inject        func(method, key string, attempt int) int
	onFirst       func()
}

func newFakeS3(t *testing.T, bucket string) *fakeS3 {
	t.Helper()
	f := &fakeS3{t: t, bucket: bucket, missingStatus: http.StatusNotFound, objects: map[string][]byte{}, attempts: map[string]int{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request) {
	key, ok := strings.CutPrefix(r.URL.Path, "/"+f.bucket+"/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="+testAccessKeyID+"/") ||
		r.Header.Get("x-amz-security-token") != testSessionToken {
		http.Error(w, "unsigned", http.StatusForbidden)
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	first := f.requests == 0
	f.requests++
	f.attempts[r.Method+" "+key]++
	status := 0
	if f.inject != nil {
		status = f.inject(r.Method, key, f.attempts[r.Method+" "+key])
	}
	if r.Method == http.MethodPut {
		f.puts = append(f.puts, key)
	}
	onFirst := f.onFirst
	f.mu.Unlock()
	if first && onFirst != nil {
		onFirst()
	}
	if status != 0 {
		http.Error(w, "injected", status)
		return
	}
	switch r.Method {
	case http.MethodGet:
		f.mu.Lock()
		data, ok := f.objects[key]
		f.mu.Unlock()
		if !ok {
			http.Error(w, "missing", f.missingStatus)
			return
		}
		w.Write(data)
	case http.MethodPut:
		sum := sha256.Sum256(body)
		if r.Header.Get("x-amz-checksum-sha256") != base64.StdEncoding.EncodeToString(sum[:]) ||
			r.Header.Get("x-amz-content-sha256") != hex.EncodeToString(sum[:]) ||
			r.ContentLength != int64(len(body)) {
			f.t.Errorf("PUT %s has wrong checksum headers or length", key)
			http.Error(w, "bad digest", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.objects[key] = body
		f.mu.Unlock()
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

func (f *fakeS3) putKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.puts...)
}

func (f *fakeS3) object(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.objects[key]
	return data, ok
}

func (f *fakeS3) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func credentialsJSON(t *testing.T, endpoint, prefix string) string {
	t.Helper()
	data, err := json.Marshal(bucketConfig{
		Bucket:          "bkt",
		Region:          "us-east-1",
		Prefix:          prefix,
		Endpoint:        endpoint,
		AccessKeyID:     testAccessKeyID,
		SecretAccessKey: testSecretAccessKey,
		SessionToken:    testSessionToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func remoteEnv(endpoint, prefix string) map[string]string {
	return map[string]string{
		"BLAXEL_CACHE_BUCKET":            "bkt",
		"BLAXEL_CACHE_REGION":            "us-east-1",
		"BLAXEL_CACHE_PREFIX":            prefix,
		"BLAXEL_CACHE_ACCESS_KEY_ID":     testAccessKeyID,
		"BLAXEL_CACHE_SECRET_ACCESS_KEY": testSecretAccessKey,
		"BLAXEL_CACHE_SESSION_TOKEN":     testSessionToken,
		"BLAXEL_CACHE_ENDPOINT":          endpoint,
	}
}

func newStore(t *testing.T) *store {
	t.Helper()
	s, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func writeObject(t *testing.T, s *store, content string) (string, int64) {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	outputID := hex.EncodeToString(sum[:])
	if err := os.WriteFile(s.objectPath(outputID), []byte(content), objectMode); err != nil {
		t.Fatal(err)
	}
	return outputID, int64(len(content))
}

func cacheID(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	logMu.Lock()
	previous := logOutput
	logOutput = &buf
	logMu.Unlock()
	t.Cleanup(func() {
		logMu.Lock()
		logOutput = previous
		logMu.Unlock()
	})
	return &buf
}

func readLogs(buf *bytes.Buffer) string {
	logMu.Lock()
	defer logMu.Unlock()
	return buf.String()
}

func setMtime(t *testing.T, at time.Time, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
