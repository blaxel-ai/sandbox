package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPushUploadsOutputsBeforeEntriesAndKeepsFailures(t *testing.T) {
	previousBackoff := pushRetryBackoff
	pushRetryBackoff = time.Millisecond
	t.Cleanup(func() { pushRetryBackoff = previousBackoff })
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

	remote := newFakeS3(t, "bkt")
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

	if code := runPush(strings.NewReader(credentialsJSON(t, remote.URL, "pfx/")), s.dir); code != 0 {
		t.Fatalf("push exited %d", code)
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
	if strings.Contains(out, testSecretAccessKey) || strings.Contains(out, testSessionToken) {
		t.Errorf("logs contain key material:\n%s", out)
	}
}

func TestPushRejectsBadCredentialsBeforeAnyRequest(t *testing.T) {
	captureLogs(t)
	remote := newFakeS3(t, "bkt")
	s := newStore(t)
	outputID, size := writeObject(t, s, "pending output")
	if err := s.appendJournal(journalRecord{actionID: cacheID("pending"), entry: entry{outputID: outputID, size: size, time: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	inputs := []string{
		"",
		"{not json",
		`{"bucket":"bkt","region":"us-east-1"}`,
		credentialsJSON(t, remote.URL, "pfx/") + strings.Repeat(" ", maxCredentialBytes),
	}
	for _, input := range inputs {
		if code := runPush(strings.NewReader(input), s.dir); code != 1 {
			t.Errorf("push with %.40q exited %d, want 1", input, code)
		}
	}
	if n := remote.requestCount(); n != 0 {
		t.Fatalf("remote got %d requests", n)
	}
}

func TestPushWithoutJournalExitsZero(t *testing.T) {
	remote := newFakeS3(t, "bkt")
	s := newStore(t)
	if code := runPush(strings.NewReader(credentialsJSON(t, remote.URL, "pfx/")), s.dir); code != 0 {
		t.Fatalf("push exited %d", code)
	}
	if n := remote.requestCount(); n != 0 {
		t.Fatalf("remote got %d requests", n)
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
