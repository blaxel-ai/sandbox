package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	pushParallelism    = 16
	pushRetries        = 2
	pushTimeout        = 2 * time.Minute
	maxCredentialBytes = 64 << 10
)

var pushRetryBackoff = 500 * time.Millisecond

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
	bucket   *bucket
	store    *store
	uploaded atomic.Int64
	failed   atomic.Int64
	bytes    atomic.Int64
}

func runPush(in io.Reader, dir string) int {
	start := time.Now()
	config, err := readBucketConfig(in)
	if err != nil {
		logf("push: %v", err)
		return 1
	}
	if dir == "" {
		logf("push: BLAXEL_GOCACHE_DIR is required")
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
	p := &pusher{bucket: newBucket(config, pushParallelism), store: s}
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
	logf("push: uploaded=%d failed=%d skipped=%d bytes=%d seconds=%.2f",
		p.uploaded.Load(), p.failed.Load(), skipped, p.bytes.Load(), time.Since(start).Seconds())
	return 0
}

func readBucketConfig(in io.Reader) (bucketConfig, error) {
	data, err := io.ReadAll(io.LimitReader(in, maxCredentialBytes+1))
	if err != nil {
		return bucketConfig{}, fmt.Errorf("read credentials from stdin: %w", err)
	}
	if len(data) > maxCredentialBytes {
		return bucketConfig{}, fmt.Errorf("credentials on stdin are over %d bytes", maxCredentialBytes)
	}
	var config bucketConfig
	if json.Unmarshal(data, &config) != nil {
		return bucketConfig{}, errors.New("credentials on stdin are not a JSON object")
	}
	if !config.complete() {
		return bucketConfig{}, errors.New("credentials need bucket, region, prefix, accessKeyId and secretAccessKey")
	}
	return config, nil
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
	ids := make([]string, 0, len(outputs))
	for id := range outputs {
		ids = append(ids, id)
	}
	return inParallel(ids, func(outputID string) uploadResult {
		return p.uploadOutput(outputID, outputs[outputID])
	})
}

func (p *pusher) uploadActions(actions map[string]journalRecord, outputs map[string]uploadResult) map[string]uploadResult {
	ids := make([]string, 0, len(actions))
	for id := range actions {
		ids = append(ids, id)
	}
	return inParallel(ids, func(actionID string) uploadResult {
		record := actions[actionID]
		if result := outputs[record.entry.outputID]; result != uploadDone {
			return result
		}
		return p.uploadAction(record)
	})
}

func (p *pusher) uploadOutput(outputID string, size int64) uploadResult {
	path, ok := p.store.object(outputID, size)
	if !ok {
		return uploadStale
	}
	sum, _ := hex.DecodeString(outputID)
	key := "o/" + outputID
	return p.record(key, size, withRetries(func(ctx context.Context) error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		return p.bucket.put(ctx, key, f, size, sum)
	}))
}

func (p *pusher) uploadAction(record journalRecord) uploadResult {
	body := []byte(record.entry.String())
	sum := sha256.Sum256(body)
	key := "a/" + record.actionID
	return p.record(key, int64(len(body)), withRetries(func(ctx context.Context) error {
		return p.bucket.put(ctx, key, bytes.NewReader(body), int64(len(body)), sum[:])
	}))
}

func (p *pusher) record(key string, size int64, err error) uploadResult {
	if err != nil {
		p.failed.Add(1)
		logf("push: %s: %v", key, err)
		return uploadFailed
	}
	p.uploaded.Add(1)
	p.bytes.Add(size)
	return uploadDone
}

func withRetries(put func(context.Context) error) error {
	var err error
	for attempt := 0; attempt <= pushRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * pushRetryBackoff)
		}
		ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
		err = put(ctx)
		cancel()
		var retryable retryableError
		if err == nil || !errors.As(err, &retryable) {
			return err
		}
	}
	return err
}

func inParallel(ids []string, work func(string) uploadResult) map[string]uploadResult {
	var mu sync.Mutex
	results := make(map[string]uploadResult, len(ids))
	slots := make(chan struct{}, pushParallelism)
	var wg sync.WaitGroup
	for _, id := range ids {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			result := work(id)
			mu.Lock()
			results[id] = result
			mu.Unlock()
		})
	}
	wg.Wait()
	return results
}
