package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPushUploadsOutputsBeforeEntriesAndKeepsFailures(t *testing.T) {
	fastRetries(t)
	logs := captureLogs(t)
	s := newStore(t)
	now := time.Now()

	shared, sharedSize := writeObject(t, s, "output shared by two actions")
	refused, refusedSize := writeObject(t, s, "output the server refuses")
	trimmedSum := sha256.Sum256([]byte("output trimmed from the local store"))
	trimmed := hex.EncodeToString(trimmedSum[:])

	recordA := journalRecord{actionID: cacheID("a"), entry: entry{outputID: shared, size: sharedSize, time: now}}
	recordB := journalRecord{actionID: cacheID("b"), entry: entry{outputID: shared, size: sharedSize, time: now}}
	recordC := journalRecord{actionID: cacheID("c"), entry: entry{outputID: refused, size: refusedSize, time: now}}
	recordD := journalRecord{actionID: cacheID("d"), entry: entry{outputID: trimmed, size: 10, time: now}}
	appendedDuringPush := journalRecord{actionID: cacheID("e"), entry: entry{outputID: shared, size: sharedSize, time: now}}
	journal := strings.Join([]string{recordA.String(), recordA.String(), recordB.String(), recordC.String(), recordD.String(), "not a journal line"}, "\n") + "\n"
	if err := os.WriteFile(s.journalPath(), []byte(journal), 0o644); err != nil {
		t.Fatal(err)
	}

	remote := newFakeCache(t)
	remote.inject = func(method, key string, attempt int) int {
		switch {
		case key == "pfx/o/"+refused:
			return http.StatusInternalServerError
		case key == "pfx/a/"+recordB.actionID && attempt == 1:
			return http.StatusServiceUnavailable
		}
		return 0
	}
	remote.onFirst = func() {
		if err := s.appendJournal(appendedDuringPush); err != nil {
			t.Error(err)
		}
	}

	if code := runPush(remote.getenv, pushStdin(), s.dir); code != 0 {
		t.Fatalf("push exited %d", code)
	}

	signs := remote.signRequests()
	if len(signs) != 2 || len(signs[0].Put) != 2 || len(signs[1].Put) != 2 {
		t.Fatalf("sign requests are %+v, want the two outputs then the two entries", signs)
	}
	for _, u := range signs[0].Put {
		if !strings.HasPrefix(u.Key, "o/") {
			t.Errorf("the first sign request holds %s, want outputs only", u.Key)
		}
	}
	puts := remote.putKeys()
	wantAttempts := map[string]int{
		"pfx/o/" + shared:                      1,
		"pfx/o/" + refused:                     1 + pushRetries,
		"pfx/a/" + recordA.actionID:            1,
		"pfx/a/" + recordB.actionID:            2,
		"pfx/a/" + recordC.actionID:            0,
		"pfx/o/" + trimmed:                     0,
		"pfx/a/" + recordD.actionID:            0,
		"pfx/a/" + appendedDuringPush.actionID: 0,
	}
	for key, want := range wantAttempts {
		if got := countOf(puts, key); got != want {
			t.Errorf("%s was PUT %d times, want %d", key, got, want)
		}
	}
	lastOutput, firstEntry := -1, len(puts)
	for i, key := range puts {
		if strings.HasPrefix(key, "pfx/o/") {
			lastOutput = i
		}
		if strings.HasPrefix(key, "pfx/a/") {
			firstEntry = min(firstEntry, i)
		}
	}
	if lastOutput < 0 || firstEntry == len(puts) || lastOutput > firstEntry {
		t.Errorf("entries were uploaded before outputs: %v", puts)
	}
	if body, _ := remote.object("pfx/a/" + recordA.actionID); string(body) != recordA.entry.String() {
		t.Errorf("entry body is %q, want %q", body, recordA.entry.String())
	}
	if body, _ := remote.object("pfx/o/" + shared); string(body) != "output shared by two actions" {
		t.Errorf("output body is %q", body)
	}

	want := recordC.String() + "\n" + appendedDuringPush.String() + "\n"
	if got, _ := os.ReadFile(s.journalPath()); string(got) != want {
		t.Errorf("journal is\n%s\nwant\n%s", got, want)
	}
	out := readLogs(logs)
	if !strings.Contains(out, "uploaded=3 failed=1 skipped=2") {
		t.Errorf("summary missing or wrong:\n%s", out)
	}
	if strings.Contains(out, testToken) || strings.Contains(out, "sig=") || strings.Contains(out, remote.store.URL) {
		t.Errorf("logs contain a token or a signed URL:\n%s", out)
	}
}

func TestPushNeedsTheCacheURLAndAProxyBeforeAnyRequest(t *testing.T) {
	captureLogs(t)
	remote := newFakeCache(t)
	s := newStore(t)
	outputID, size := writeObject(t, s, "pending output")
	if err := s.appendJournal(journalRecord{actionID: cacheID("pending"), entry: entry{outputID: outputID, size: size, time: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	envs := []map[string]string{
		nil,
		{"BLAXEL_CACHE_PROXY": remote.proxy.URL},
		{"BLAXEL_CACHE_URL": remote.env()["BLAXEL_CACHE_URL"]},
		{"BLAXEL_CACHE_URL": "not a url", "BLAXEL_CACHE_PROXY": remote.proxy.URL},
	}
	for _, env := range envs {
		if code := runPush(func(name string) string { return env[name] }, pushStdin(), s.dir); code != 1 {
			t.Errorf("push with %v exited %d, want 1", env, code)
		}
	}
	if n := len(remote.signRequests()) + remote.requestCount(); n != 0 {
		t.Fatalf("the cache got %d requests", n)
	}
}

func TestPushNeedsItsCodeOnStdinBeforeAnyRequest(t *testing.T) {
	captureLogs(t)
	remote := newFakeCache(t)
	s := newStore(t)
	outputID, size := writeObject(t, s, "pending output")
	if err := s.appendJournal(journalRecord{actionID: cacheID("pending"), entry: entry{outputID: outputID, size: size, time: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	journal, _ := os.ReadFile(s.journalPath())
	stdins := map[string]string{
		"nothing":            "",
		"an empty line":      "\n",
		"no line end":        testPushCode,
		"not hex":            strings.Repeat("zz", 32) + "\n",
		"too short":          "abc123\n",
		"too long":           strings.Repeat("ab", maxPushCode) + "\n",
		"a header break":     testPushCode + "\r\nX-Other: 1\n",
		"padded with spaces": " " + testPushCode + "\n",
	}
	for name, stdin := range stdins {
		if code := runPush(remote.getenv, strings.NewReader(stdin), s.dir); code != 1 {
			t.Errorf("push with %s on stdin exited %d, want 1", name, code)
		}
	}
	if n := len(remote.signRequests()) + remote.requestCount(); n != 0 {
		t.Fatalf("the cache got %d requests", n)
	}
	if got, _ := os.ReadFile(s.journalPath()); string(got) != string(journal) {
		t.Fatal("a push without its code changed the journal")
	}
}

func TestPushWithAnotherCodeIsRefusedAndKeepsItsJournal(t *testing.T) {
	captureLogs(t)
	remote := newFakeCache(t)
	s := newStore(t)
	outputID, size := writeObject(t, s, "pending output")
	if err := s.appendJournal(journalRecord{actionID: cacheID("pending"), entry: entry{outputID: outputID, size: size, time: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	journal, _ := os.ReadFile(s.journalPath())
	if code := runPush(remote.getenv, strings.NewReader(strings.Repeat("0", 64)+"\n"), s.dir); code != 0 {
		t.Fatalf("push exited %d", code)
	}
	if n := len(remote.signRequests()); n != 1 {
		t.Fatalf("push asked to sign %d times after a refusal, want 1", n)
	}
	if n := len(remote.putKeys()); n != 0 {
		t.Fatalf("%d uploads with the wrong code", n)
	}
	if got, _ := os.ReadFile(s.journalPath()); string(got) != string(journal) {
		t.Fatal("refused uploads left the journal")
	}
}

func TestPushSendsItsCodeOnEverySignRequest(t *testing.T) {
	captureLogs(t)
	remote := newFakeCache(t)
	s := newStore(t)
	for i := range maxSignKeys + 1 {
		outputID, size := writeObject(t, s, fmt.Sprintf("coded output %d", i))
		if err := s.appendJournal(journalRecord{actionID: cacheID(fmt.Sprint("coded", i)), entry: entry{outputID: outputID, size: size, time: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
	if code := runPush(remote.getenv, pushStdin(), s.dir); code != 0 {
		t.Fatalf("push exited %d", code)
	}
	codes := remote.signPushCodes()
	if len(codes) != 4 {
		t.Fatalf("%d sign requests, want 4", len(codes))
	}
	for i, code := range codes {
		if code != testPushCode {
			t.Errorf("sign request %d carried push code %q", i, code)
		}
	}
}

func TestPushWithoutJournalExitsZero(t *testing.T) {
	remote := newFakeCache(t)
	s := newStore(t)
	if code := runPush(remote.getenv, pushStdin(), s.dir); code != 0 {
		t.Fatalf("push exited %d", code)
	}
	if n := len(remote.signRequests()) + remote.requestCount(); n != 0 {
		t.Fatalf("the cache got %d requests", n)
	}
}

func TestPushStopsWhenTheCacheRefusesUploads(t *testing.T) {
	logs := captureLogs(t)
	remote := newFakeCache(t)
	remote.signStatus = func(signRequest) int { return http.StatusForbidden }
	s := newStore(t)
	var journal strings.Builder
	for i := range maxSignKeys + 10 {
		outputID, size := writeObject(t, s, fmt.Sprintf("output %d", i))
		fmt.Fprintln(&journal, journalRecord{actionID: cacheID(fmt.Sprint(i)), entry: entry{outputID: outputID, size: size, time: time.Now()}})
	}
	if err := os.WriteFile(s.journalPath(), []byte(journal.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := runPush(remote.getenv, pushStdin(), s.dir); code != 0 {
		t.Fatalf("push exited %d", code)
	}
	if n := len(remote.signRequests()); n != 1 {
		t.Fatalf("push asked to sign %d times after a refusal, want 1", n)
	}
	if got, _ := os.ReadFile(s.journalPath()); string(got) != journal.String() {
		t.Fatal("refused uploads left the journal")
	}
	if out := readLogs(logs); strings.Count(out, "\n") != 2 || !strings.Contains(out, fmt.Sprintf("uploaded=0 failed=%d", maxSignKeys+10)) {
		t.Fatalf("want one refusal line and the summary, got:\n%s", out)
	}
}

func TestPushSignsAtMostTheKeyLimitPerRequest(t *testing.T) {
	captureLogs(t)
	remote := newFakeCache(t)
	s := newStore(t)
	total := maxSignKeys + 44
	for i := range total {
		outputID, size := writeObject(t, s, fmt.Sprintf("chunked output %d", i))
		if err := s.appendJournal(journalRecord{actionID: cacheID(fmt.Sprint("chunk", i)), entry: entry{outputID: outputID, size: size, time: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
	if code := runPush(remote.getenv, pushStdin(), s.dir); code != 0 {
		t.Fatalf("push exited %d", code)
	}
	var sizes []int
	for _, sign := range remote.signRequests() {
		sizes = append(sizes, len(sign.Put))
	}
	if fmt.Sprint(sizes) != fmt.Sprint([]int{maxSignKeys, 44, maxSignKeys, 44}) {
		t.Fatalf("sign request sizes are %v", sizes)
	}
	if n := len(remote.putKeys()); n != 2*total {
		t.Fatalf("%d uploads, want %d", n, 2*total)
	}
	if data, _ := os.ReadFile(s.journalPath()); len(data) > 0 {
		t.Fatal("journal still has lines after a clean push")
	}
}

func countOf(keys []string, key string) int {
	n := 0
	for _, k := range keys {
		if k == key {
			n++
		}
	}
	return n
}

func TestPushFindsTheCacheOnTheRunnerDisk(t *testing.T) {
	env := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}
	disk := func(exists bool) func(string) bool {
		return func(path string) bool { return exists && path == "/runner" }
	}
	cases := []struct {
		name   string
		getenv func(string) string
		isDir  func(string) bool
		want   string
	}{
		{"named directory", env(map[string]string{"BLAXEL_GOCACHE_DIR": "/elsewhere/go-prog"}), disk(true), "/elsewhere/go-prog"},
		{"runner volume", env(nil), disk(true), "/runner/cache/go-prog"},
		{"no runner volume", env(nil), disk(false), "/tmp/runner/cache/go-prog"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := pushDir(c.getenv, c.isDir); got != c.want {
				t.Fatalf("pushDir = %q, want %q", got, c.want)
			}
		})
	}
}
