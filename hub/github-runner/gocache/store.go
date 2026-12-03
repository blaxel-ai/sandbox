package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	objectMode      = 0o644
	maxJournalBytes = 256 << 20
	trimMarker      = "trim.txt"
	seedMarker      = "seeded"
	trimInterval    = 24 * time.Hour
	trimAge         = 5 * 24 * time.Hour
	markUsedAge     = time.Hour
)

type store struct {
	dir          string
	journalLimit int64
	journalFull  atomic.Bool
}

type entry struct {
	outputID string
	size     int64
	time     time.Time
}

type journalRecord struct {
	actionID string
	entry    entry
}

func openStore(dir string) (*store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for _, sub := range []string{"a", "o"} {
		if err := os.MkdirAll(filepath.Join(abs, sub), 0o755); err != nil {
			return nil, err
		}
	}
	return &store{dir: abs, journalLimit: maxJournalBytes}, nil
}

func (s *store) objectPath(outputID string) string {
	return filepath.Join(s.dir, "o", outputID)
}

func (s *store) entryPath(actionID string) string {
	return filepath.Join(s.dir, "a", actionID)
}

func (s *store) journalPath() string {
	return filepath.Join(s.dir, "journal")
}

func (e entry) String() string {
	return fmt.Sprintf("v1 %s %d %d", e.outputID, e.size, e.time.UnixNano())
}

func (r journalRecord) String() string {
	return fmt.Sprintf("%s %s %d %d", r.actionID, r.entry.outputID, r.entry.size, r.entry.time.UnixNano())
}

func parseEntry(text string) (entry, error) {
	fields := strings.Fields(text)
	if len(fields) != 4 || fields[0] != "v1" {
		return entry{}, errors.New("malformed cache entry")
	}
	return parseEntryFields(fields[1:])
}

func parseJournalRecord(line string) (journalRecord, error) {
	fields := strings.Fields(line)
	if len(fields) != 4 || !isCacheID(fields[0]) {
		return journalRecord{}, errors.New("malformed journal line")
	}
	e, err := parseEntryFields(fields[1:])
	return journalRecord{actionID: fields[0], entry: e}, err
}

func parseEntryFields(fields []string) (entry, error) {
	if !isCacheID(fields[0]) {
		return entry{}, errors.New("malformed output id")
	}
	size, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || size < 0 {
		return entry{}, errors.New("malformed size")
	}
	nanos, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return entry{}, errors.New("malformed time")
	}
	return entry{outputID: fields[0], size: size, time: time.Unix(0, nanos)}, nil
}

func isCacheID(id string) bool {
	if len(id) != 2*sha256.Size {
		return false
	}
	for _, c := range id {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

func (s *store) lookup(actionID string) (entry, string, bool) {
	entryPath := s.entryPath(actionID)
	data, err := os.ReadFile(entryPath)
	if err != nil {
		return entry{}, "", false
	}
	e, err := parseEntry(string(data))
	if err != nil {
		return entry{}, "", false
	}
	path, ok := s.object(e.outputID, e.size)
	if ok {
		s.markUsed(entryPath)
		s.markUsed(path)
	}
	return e, path, ok
}

func (s *store) has(actionID string) bool {
	_, err := os.Stat(s.entryPath(actionID))
	return err == nil
}

func (s *store) seeded() bool {
	_, err := os.Stat(filepath.Join(s.dir, seedMarker))
	return err == nil
}

func (s *store) markSeeded() error {
	return os.WriteFile(filepath.Join(s.dir, seedMarker), nil, 0o644)
}

func (s *store) seedEntry(actionID string, e entry, at time.Time) error {
	tmp, err := s.entryTemp(e)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := os.Chtimes(tmp, at, at); err != nil {
		return err
	}
	return os.Link(tmp, s.entryPath(actionID))
}

func (s *store) recentEntries(since time.Time, skip map[string]bool) []journalRecord {
	files, err := os.ReadDir(filepath.Join(s.dir, "a"))
	if err != nil {
		return nil
	}
	type used struct {
		record journalRecord
		at     time.Time
	}
	var found []used
	for _, f := range files {
		actionID := f.Name()
		if !f.Type().IsRegular() || !isCacheID(actionID) || skip[actionID] {
			continue
		}
		info, err := f.Info()
		if err != nil || info.ModTime().Before(since) {
			continue
		}
		data, err := os.ReadFile(s.entryPath(actionID))
		if err != nil {
			continue
		}
		e, err := parseEntry(string(data))
		if err != nil {
			continue
		}
		if _, ok := s.object(e.outputID, e.size); ok {
			found = append(found, used{journalRecord{actionID: actionID, entry: e}, info.ModTime()})
		}
	}
	slices.SortFunc(found, func(a, b used) int { return b.at.Compare(a.at) })
	records := make([]journalRecord, 0, min(len(found), maxIndexRecords))
	var total int64
	for _, u := range found {
		if len(records) == maxIndexRecords || total+u.record.entry.size > maxSeedBytes {
			break
		}
		total += u.record.entry.size
		records = append(records, u.record)
	}
	slices.Reverse(records)
	return records
}

func (s *store) object(outputID string, size int64) (string, bool) {
	path := s.objectPath(outputID)
	info, err := os.Stat(path)
	return path, err == nil && info.Mode().IsRegular() && info.Size() == size
}

func (s *store) markUsed(path string) {
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	if now := time.Now(); now.Sub(info.ModTime()) > markUsedAge {
		os.Chtimes(path, now, now)
	}
}

func (s *store) createTemp() (*os.File, error) {
	return os.CreateTemp(s.dir, ".tmp-")
}

func (s *store) commitObject(tmp string, outputID string, size int64) (string, error) {
	if path, ok := s.object(outputID, size); ok {
		os.Remove(tmp)
		s.markUsed(path)
		return path, nil
	}
	path := s.objectPath(outputID)
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return path, nil
}

func (s *store) writeEntry(actionID string, e entry) error {
	tmp, err := s.entryTemp(e)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, s.entryPath(actionID)); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (s *store) entryTemp(e entry) (string, error) {
	f, err := s.createTemp()
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(e.String())
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(f.Name(), objectMode)
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (s *store) appendJournal(record journalRecord) error {
	f, err := os.OpenFile(s.journalPath(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	unlock, err := lockFile(f)
	if err != nil {
		return err
	}
	defer unlock()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() > s.journalLimit {
		if s.journalFull.CompareAndSwap(false, true) {
			logf("journal is over %d bytes, new puts stay local until a push drains it", s.journalLimit)
		}
		return nil
	}
	_, err = f.WriteString(record.String() + "\n")
	return err
}

func (s *store) readJournal() ([]byte, error) {
	f, err := os.Open(s.journalPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	unlock, err := lockFile(f)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return io.ReadAll(f)
}

func (s *store) removeJournalLines(done map[string]bool) error {
	if len(done) == 0 {
		return nil
	}
	f, err := os.OpenFile(s.journalPath(), os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	unlock, err := lockFile(f)
	if err != nil {
		return err
	}
	defer unlock()
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	kept := make([]byte, 0, len(data))
	for rest := data; len(rest) > 0; {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line = rest[:i+1]
		}
		rest = rest[len(line):]
		if !done[string(bytes.TrimSuffix(line, []byte("\n")))] {
			kept = append(kept, line...)
		}
	}
	if len(kept) == len(data) {
		return nil
	}
	if _, err := f.WriteAt(kept, 0); err != nil {
		return err
	}
	return f.Truncate(int64(len(kept)))
}

func (s *store) trim(now time.Time) {
	marker := filepath.Join(s.dir, trimMarker)
	if info, err := os.Stat(marker); err == nil && now.Sub(info.ModTime()) < trimInterval {
		return
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		logf("trim: %v", err)
		return
	}
	os.Chtimes(marker, now, now)
	cutoff := now.Add(-trimAge)
	for _, sub := range []string{"a", "o", ""} {
		dir := filepath.Join(s.dir, sub)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.Type().IsRegular() || sub == "" && !strings.HasPrefix(e.Name(), ".tmp-") {
				continue
			}
			if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
				os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
}

func lockFile(f *os.File) (func(), error) {
	fd := int(f.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX); err != nil {
		return nil, err
	}
	return func() { syscall.Flock(fd, syscall.LOCK_UN) }, nil
}
