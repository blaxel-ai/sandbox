package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	indexAge        = 24 * time.Hour
	pushParallelism = 16
	pushRetries     = 2
	pushTimeout     = 2 * time.Minute
	maxPushCode     = 128
)

var pushCodeFormat = regexp.MustCompile(`^[0-9a-f]{32,128}$`)

type uploadResult int

const (
	uploadFailed uploadResult = iota
	uploadDone
	uploadStale
)

type pushPlan struct {
	outputs   map[string]int64
	actions   map[string]journalRecord
	lines     map[string][]string
	malformed []string
}

type pusher struct {
	client   *client
	store    *store
	refused  error
	uploaded atomic.Int64
	failed   atomic.Int64
	bytes    atomic.Int64
}

type pendingUpload struct {
	id     string
	upload upload
	open   func() (io.ReadCloser, error)
}

func runPush(getenv func(string) string, stdin io.Reader, dir string) int {
	start := time.Now()
	c, err := clientFromEnv(getenv, pushParallelism)
	if err == nil && c == nil {
		err = errors.New("BLAXEL_CACHE_URL is required")
	}
	if err != nil {
		logf("push: %v", err)
		return 1
	}
	if dir == "" {
		logf("push: BLAXEL_GOCACHE_DIR is required")
		return 1
	}
	if c.push, err = readPushCode(stdin); err != nil {
		logf("push: %v", err)
		return 1
	}
	s, err := openStore(dir)
	if err != nil {
		logf("push: open %s: %v", dir, err)
		return 1
	}
	journal, err := s.readJournal()
	if err != nil {
		logf("push: read journal: %v", err)
		return 1
	}
	plan := planPush(journal)
	if len(plan.lines) == 0 && len(plan.malformed) == 0 {
		return 0
	}
	p := &pusher{client: c, store: s}
	outputs := p.uploadOutputs(plan.outputs)
	actions := p.uploadActions(plan.actions, outputs)
	done := map[string]bool{}
	for _, line := range plan.malformed {
		done[line] = true
	}
	skipped := len(plan.malformed)
	for actionID, result := range actions {
		if result == uploadFailed {
			continue
		}
		for _, line := range plan.lines[actionID] {
			done[line] = true
		}
		if result == uploadStale {
			skipped += len(plan.lines[actionID])
		}
	}
	if err := s.removeJournalLines(done); err != nil {
		logf("push: update journal: %v", err)
	}
	indexed, err := p.uploadIndex(start)
	if err != nil {
		logf("push: index: %v", err)
	}
	logf("push: uploaded=%d failed=%d skipped=%d bytes=%d indexed=%d seconds=%.2f",
		p.uploaded.Load(), p.failed.Load(), skipped, p.bytes.Load(), indexed, time.Since(start).Seconds())
	return 0
}

func (p *pusher) uploadIndex(now time.Time) (int, error) {
	if p.refused != nil {
		return 0, nil
	}
	journal, err := p.store.readJournal()
	if err != nil {
		return 0, err
	}
	skip := map[string]bool{indexActionID: true}
	for actionID := range planPush(journal).actions {
		skip[actionID] = true
	}
	records := p.store.recentEntries(now.Add(-indexAge), skip)
	if len(records) == 0 {
		return 0, nil
	}
	var index bytes.Buffer
	for _, record := range records {
		index.WriteString(record.String())
		index.WriteByte('\n')
	}
	sum := sha256.Sum256(index.Bytes())
	pointer := []byte(entry{outputID: hex.EncodeToString(sum[:]), size: int64(index.Len()), time: now}.String())
	pointerSum := sha256.Sum256(pointer)
	uploads := []struct {
		upload upload
		body   []byte
	}{
		{upload{Key: "o/" + hex.EncodeToString(sum[:]), Size: int64(index.Len()), SHA256: hex.EncodeToString(sum[:])}, index.Bytes()},
		{upload{Key: "a/" + indexActionID, Size: int64(len(pointer)), SHA256: hex.EncodeToString(pointerSum[:])}, pointer},
	}
	answer, err := p.client.sign(signRequest{Put: []upload{uploads[0].upload, uploads[1].upload}})
	if err != nil {
		return 0, err
	}
	for _, u := range uploads {
		target, ok := answer.Put[u.upload.Key]
		if !ok {
			return 0, errors.New("the build cache did not sign the index")
		}
		if err := withRetries(pushRetries, pushTimeout, func(ctx context.Context) error {
			return p.client.put(ctx, target, bytes.NewReader(u.body), u.upload.Size)
		}); err != nil {
			return 0, err
		}
	}
	return len(records), nil
}

func readPushCode(stdin io.Reader) (string, error) {
	line, err := bufio.NewReader(io.LimitReader(stdin, maxPushCode+1)).ReadString('\n')
	if err != nil {
		return "", errors.New("no push code on stdin")
	}
	code := strings.TrimSuffix(line, "\n")
	if !pushCodeFormat.MatchString(code) {
		return "", errors.New("the push code on stdin is not valid")
	}
	return code, nil
}

func planPush(journal []byte) pushPlan {
	plan := pushPlan{
		outputs: map[string]int64{},
		actions: map[string]journalRecord{},
		lines:   map[string][]string{},
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(journal), "\n") {
		if line == "" || seen[line] {
			continue
		}
		seen[line] = true
		record, err := parseJournalRecord(line)
		if err != nil {
			plan.malformed = append(plan.malformed, line)
			continue
		}
		plan.actions[record.actionID] = record
		plan.lines[record.actionID] = append(plan.lines[record.actionID], line)
	}
	for _, record := range plan.actions {
		plan.outputs[record.entry.outputID] = record.entry.size
	}
	return plan
}

func (p *pusher) uploadOutputs(outputs map[string]int64) map[string]uploadResult {
	results := make(map[string]uploadResult, len(outputs))
	pending := make([]pendingUpload, 0, len(outputs))
	for outputID, size := range outputs {
		path, ok := p.store.object(outputID, size)
		if !ok {
			results[outputID] = uploadStale
			continue
		}
		pending = append(pending, pendingUpload{
			id:     outputID,
			upload: upload{Key: "o/" + outputID, Size: size, SHA256: outputID},
			open:   func() (io.ReadCloser, error) { return os.Open(path) },
		})
	}
	maps.Copy(results, p.uploadAll(pending))
	return results
}

func (p *pusher) uploadActions(actions map[string]journalRecord, outputs map[string]uploadResult) map[string]uploadResult {
	results := make(map[string]uploadResult, len(actions))
	pending := make([]pendingUpload, 0, len(actions))
	for actionID, record := range actions {
		if result := outputs[record.entry.outputID]; result != uploadDone {
			results[actionID] = result
			continue
		}
		body := []byte(record.entry.String())
		sum := sha256.Sum256(body)
		pending = append(pending, pendingUpload{
			id:     actionID,
			upload: upload{Key: "a/" + actionID, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])},
			open:   func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil },
		})
	}
	maps.Copy(results, p.uploadAll(pending))
	return results
}

func (p *pusher) uploadAll(pending []pendingUpload) map[string]uploadResult {
	results := make(map[string]uploadResult, len(pending))
	for chunk := range slices.Chunk(pending, maxSignKeys) {
		targets, err := p.sign(chunk)
		if err != nil {
			p.failed.Add(int64(len(chunk)))
			for _, item := range chunk {
				results[item.id] = uploadFailed
			}
			continue
		}
		maps.Copy(results, inParallel(chunk, func(item pendingUpload) uploadResult {
			target, ok := targets[item.upload.Key]
			if !ok {
				return p.record(item.upload, errors.New("the build cache did not sign this upload"))
			}
			return p.record(item.upload, withRetries(pushRetries, pushTimeout, func(ctx context.Context) error {
				body, err := item.open()
				if err != nil {
					return err
				}
				defer body.Close()
				return p.client.put(ctx, target, body, item.upload.Size)
			}))
		}))
	}
	return results
}

func (p *pusher) sign(chunk []pendingUpload) (map[string]signedUpload, error) {
	if p.refused != nil {
		return nil, p.refused
	}
	uploads := make([]upload, len(chunk))
	for i, item := range chunk {
		uploads[i] = item.upload
	}
	answer, err := p.client.sign(signRequest{Put: uploads})
	if err != nil {
		logf("push: sign %d uploads: %v", len(chunk), err)
		if errors.Is(err, errForbidden) || errors.Is(err, errCacheOff) {
			p.refused = err
		}
		return nil, err
	}
	return answer.Put, nil
}

func (p *pusher) record(item upload, err error) uploadResult {
	if err != nil {
		p.failed.Add(1)
		logf("push: %s: %v", item.Key, err)
		return uploadFailed
	}
	p.uploaded.Add(1)
	p.bytes.Add(item.Size)
	return uploadDone
}

func inParallel(pending []pendingUpload, work func(pendingUpload) uploadResult) map[string]uploadResult {
	var mu sync.Mutex
	results := make(map[string]uploadResult, len(pending))
	slots := make(chan struct{}, pushParallelism)
	var wg sync.WaitGroup
	for _, item := range pending {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			result := work(item)
			mu.Lock()
			results[item.id] = result
			mu.Unlock()
		})
	}
	wg.Wait()
	return results
}
