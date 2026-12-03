package main

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJournalStopsGrowingOverLimit(t *testing.T) {
	logs := captureLogs(t)
	s := newStore(t)
	s.journalLimit = 1
	for _, name := range []string{"first", "second", "third"} {
		record := journalRecord{actionID: cacheID(name), entry: entry{outputID: cacheID("out"), size: 1, time: time.Now()}}
		if err := s.appendJournal(record); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(s.journalPath())
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(data), "\n"); lines != 1 {
		t.Fatalf("journal has %d lines, want 1", lines)
	}
	if n := strings.Count(readLogs(logs), "journal is over"); n != 1 {
		t.Fatalf("logged the full journal %d times, want once", n)
	}
}

func TestTrimDeletesFilesUnusedForFiveDaysOncePerDay(t *testing.T) {
	s := newStore(t)
	now := time.Now()
	sixDaysAgo := now.Add(-6 * 24 * time.Hour)
	fourDaysAgo := now.Add(-4 * 24 * time.Hour)
	oldOutput, _ := writeObject(t, s, "old output")
	recentOutput, _ := writeObject(t, s, "recent output")
	oldEntry := s.entryPath(cacheID("old"))
	recentEntry := s.entryPath(cacheID("recent"))
	staleTemp := filepath.Join(s.dir, ".tmp-123")
	for _, path := range []string{oldEntry, recentEntry, staleTemp, s.journalPath()} {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setMtime(t, sixDaysAgo, s.objectPath(oldOutput), oldEntry, staleTemp, s.journalPath())
	setMtime(t, fourDaysAgo, s.objectPath(recentOutput), recentEntry)

	s.trim(now)
	for _, path := range []string{s.objectPath(oldOutput), oldEntry, staleTemp} {
		if exists(path) {
			t.Errorf("%s survived the trim", path)
		}
	}
	for _, path := range []string{s.objectPath(recentOutput), recentEntry, s.journalPath(), filepath.Join(s.dir, trimMarker)} {
		if !exists(path) {
			t.Errorf("%s was removed", path)
		}
	}

	lateEntry := s.entryPath(cacheID("late"))
	if err := os.WriteFile(lateEntry, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	setMtime(t, sixDaysAgo, lateEntry)
	s.trim(now.Add(time.Hour))
	if !exists(lateEntry) {
		t.Fatal("trimmed again within 24 hours")
	}
	s.trim(now.Add(25 * time.Hour))
	if exists(lateEntry) {
		t.Fatal("did not trim after 24 hours")
	}
}

func TestLocalHitRefreshesFilesOlderThanAnHour(t *testing.T) {
	s := newStore(t)
	c := &cache{store: s}
	outputID, size := writeObject(t, s, "cached output")
	actionID := cacheID("hit")
	if err := s.writeEntry(actionID, entry{outputID: outputID, size: size, time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	actionBytes, _ := hex.DecodeString(actionID)
	paths := []string{s.entryPath(actionID), s.objectPath(outputID)}

	setMtime(t, time.Now().Add(-2*time.Hour), paths...)
	if res := c.get(request{ID: 1, Command: "get", ActionID: actionBytes}); res.Miss || res.DiskPath != s.objectPath(outputID) {
		t.Fatalf("got %+v, want a local hit", res)
	}
	for _, path := range paths {
		if info, _ := os.Stat(path); time.Since(info.ModTime()) > time.Minute {
			t.Errorf("%s was not refreshed", path)
		}
	}

	halfHourAgo := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	setMtime(t, halfHourAgo, paths...)
	c.get(request{ID: 2, Command: "get", ActionID: actionBytes})
	for _, path := range paths {
		if info, _ := os.Stat(path); !info.ModTime().Equal(halfHourAgo) {
			t.Errorf("%s was refreshed although it was used %v ago", path, time.Since(info.ModTime()).Round(time.Minute))
		}
	}
}

func TestSeedLeavesAnEntryAJobAlreadyWrote(t *testing.T) {
	s := newStore(t)
	actionID := cacheID("used by the job")
	used := entry{outputID: cacheID("job output"), size: 1, time: time.Now()}
	if err := s.writeEntry(actionID, used); err != nil {
		t.Fatal(err)
	}
	seeded := entry{outputID: cacheID("indexed output"), size: 2, time: time.Now().Add(-time.Hour)}
	if err := s.seedEntry(actionID, seeded, time.Now().Add(-seedAge)); !errors.Is(err, os.ErrExist) {
		t.Fatalf("seeding over the job's entry returned %v, want it to find the entry there", err)
	}
	data, err := os.ReadFile(s.entryPath(actionID))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := parseEntry(string(data)); err != nil || got.outputID != used.outputID || got.size != used.size {
		t.Fatalf("entry is %q, want the job's %q", data, used.String())
	}
	if info, _ := os.Stat(s.entryPath(actionID)); time.Since(info.ModTime()) > time.Minute {
		t.Errorf("the job's entry looks used %v ago, a push would leave it out of the index", time.Since(info.ModTime()).Round(time.Minute))
	}
	if temps, _ := filepath.Glob(filepath.Join(s.dir, ".tmp-*")); len(temps) > 0 {
		t.Errorf("left temp files: %v", temps)
	}
}
