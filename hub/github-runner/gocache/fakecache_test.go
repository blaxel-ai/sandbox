package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testSignHost    = "controlplane.test"
	testSignPath    = "/v0/webhook/github/runners/cache"
	testTokenHeader = "X-Blaxel-Runner-Cache"
	testPushHeader  = "X-Runner-Push"
	testToken       = "runner-cache-token"
	testPrefix      = "pfx/"
)

var (
	testPushCode       = strings.Repeat("5e", 32)
	testSigningKey     = []byte("fake-store-signing-key")
	testCacheKeyFormat = regexp.MustCompile(`^[ao]/[0-9a-f]{64}$`)
)

type fakeCache struct {
	t             *testing.T
	store         *httptest.Server
	proxy         *httptest.Server
	missingStatus int
	mu            sync.Mutex
	objects       map[string][]byte
	attempts      map[string]int
	puts          []string
	requests      int
	signs         []signRequest
	pushCodes     []string
	inject        func(method, key string, attempt int) int
	signStatus    func(signRequest) int
	signGate      chan struct{}
	holdSign      func(signRequest) bool
	onFirst       func()
}

func newFakeCache(t *testing.T) *fakeCache {
	t.Helper()
	f := &fakeCache{t: t, missingStatus: http.StatusForbidden, objects: map[string][]byte{}, attempts: map[string]int{}}
	f.store = httptest.NewServer(http.HandlerFunc(f.serveStore))
	f.proxy = httptest.NewServer(http.HandlerFunc(f.serveProxy))
	t.Cleanup(f.store.Close)
	t.Cleanup(f.proxy.Close)
	return f
}

func (f *fakeCache) env() map[string]string {
	return map[string]string{
		"BLAXEL_CACHE_URL":   "http://" + testSignHost + testSignPath,
		"BLAXEL_CACHE_PROXY": f.proxy.URL,
	}
}

func (f *fakeCache) getenv(name string) string {
	return f.env()[name]
}

func (f *fakeCache) serveProxy(w http.ResponseWriter, r *http.Request) {
	if r.URL.Host != testSignHost || r.URL.Path != testSignPath || r.Method != http.MethodPost {
		f.t.Errorf("the proxy got %s %s://%s%s, only cache signing may go through it", r.Method, r.URL.Scheme, r.URL.Host, r.URL.Path)
		http.Error(w, "no route", http.StatusBadGateway)
		return
	}
	if r.Header.Get(testTokenHeader) != "" {
		f.t.Error("the client sent a cache token itself")
	}
	for name := range r.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-blaxel-") {
			r.Header.Del(name)
		}
	}
	r.Header.Set(testTokenHeader, testToken)
	f.serveSign(w, r)
}

func (f *fakeCache) serveSign(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(testTokenHeader) != testToken {
		http.Error(w, "no token", http.StatusUnauthorized)
		return
	}
	var request signRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		f.t.Errorf("sign request is not JSON: %v", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	push := r.Header.Get(testPushHeader)
	f.mu.Lock()
	f.signs = append(f.signs, request)
	f.pushCodes = append(f.pushCodes, push)
	status := 0
	if f.signStatus != nil {
		status = f.signStatus(request)
	}
	if status == 0 && (len(request.Put) > 0 || push != "") && push != testPushCode {
		status = http.StatusForbidden
	}
	gate := f.signGate
	if f.holdSign != nil && !f.holdSign(request) {
		gate = nil
	}
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if status != 0 {
		http.Error(w, "injected", status)
		return
	}
	if n := len(request.Get) + len(request.Put); n == 0 || n > maxSignKeys {
		f.t.Errorf("sign request has %d keys", n)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	answer := signAnswer{Get: map[string]string{}, Put: map[string]signedUpload{}}
	for _, key := range request.Get {
		if !testCacheKeyFormat.MatchString(key) {
			f.t.Errorf("get %q is not a cache key", key)
		}
		answer.Get[key] = f.signedURL(http.MethodGet, key, "", "")
	}
	for _, u := range request.Put {
		sum, err := hex.DecodeString(u.SHA256)
		if !testCacheKeyFormat.MatchString(u.Key) || err != nil || len(sum) != sha256.Size ||
			strings.HasPrefix(u.Key, "o/") && u.Key[2:] != u.SHA256 {
			f.t.Errorf("put %+v is not a valid upload", u)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		answer.Put[u.Key] = signedUpload{URL: f.signedURL(http.MethodPut, u.Key, strconv.FormatInt(u.Size, 10), base64.StdEncoding.EncodeToString(sum))}
	}
	json.NewEncoder(w).Encode(answer)
}

func (f *fakeCache) signedURL(method, key, size, checksum string) string {
	query := url.Values{"size": {size}, "checksum": {checksum}, "sig": {storeSignature(method, testPrefix+key, size, checksum)}}
	return f.store.URL + "/" + testPrefix + key + "?" + query.Encode()
}

func storeSignature(method, path, size, checksum string) string {
	mac := hmac.New(sha256.New, testSigningKey)
	mac.Write([]byte(method + "\n" + path + "\n" + size + "\n" + checksum))
	return hex.EncodeToString(mac.Sum(nil))
}

func (f *fakeCache) serveStore(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.RequestURI, "/") {
		f.t.Errorf("store request %s %s came through a proxy", r.Method, r.URL.Path)
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	query := r.URL.Query()
	if !hmac.Equal([]byte(query.Get("sig")), []byte(storeSignature(r.Method, key, query.Get("size"), query.Get("checksum")))) {
		http.Error(w, "SignatureDoesNotMatch", http.StatusForbidden)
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
			http.Error(w, "AccessDenied", f.missingStatus)
			return
		}
		w.Write(data)
	case http.MethodPut:
		sum := sha256.Sum256(body)
		if query.Get("checksum") != base64.StdEncoding.EncodeToString(sum[:]) ||
			query.Get("size") != strconv.Itoa(len(body)) || r.ContentLength != int64(len(body)) {
			f.t.Errorf("PUT %s does not match the signed size and checksum", key)
			http.Error(w, "BadDigest", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.objects[key] = body
		f.mu.Unlock()
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

func (f *fakeCache) putKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.puts...)
}

func (f *fakeCache) object(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.objects[key]
	return data, ok
}

func (f *fakeCache) setObject(key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = data
}

func (f *fakeCache) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func (f *fakeCache) signPushCodes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.pushCodes...)
}

func pushStdin() io.Reader {
	return strings.NewReader(testPushCode + "\n")
}

func (f *fakeCache) signRequests() []signRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]signRequest(nil), f.signs...)
}

func fastRetries(t *testing.T) {
	t.Helper()
	previous := retryBackoff
	retryBackoff = time.Millisecond
	t.Cleanup(func() { retryBackoff = previous })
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
