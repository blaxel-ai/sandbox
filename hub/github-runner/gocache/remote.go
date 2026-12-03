package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	entryTimeout      = 3 * time.Second
	bodyTimeout       = 15 * time.Second
	minBodyRate       = 1 << 20
	maxRemoteFailures = 16
	maxRemoteFetches  = 32
	maxSignCalls      = 4
	maxEntryBytes     = 1 << 10
	maxIndexBytes     = 32 << 20
	maxIndexRecords   = 100_000
	maxSeedBytes      = 8 << 30
	indexWait         = 5 * time.Second
	stopWait          = 2 * time.Second
	seedAge           = indexAge + time.Hour
)

var indexActionID = func() string {
	sum := sha256.Sum256([]byte("blaxel-gocache index v1"))
	return hex.EncodeToString(sum[:])
}()

type remote struct {
	client   *client
	signer   *batcher
	store    *store
	budget   int64
	ctx      context.Context
	stop     context.CancelFunc
	workers  sync.WaitGroup
	ready    chan struct{}
	index    map[string]entry
	order    []journalRecord
	mu       sync.Mutex
	flights  map[string]*flight
	failures atomic.Int32
	disabled atomic.Bool
}

type flight struct {
	done chan struct{}
	path string
	err  error
}

type signFailure struct {
	err error
}

func (e signFailure) Error() string { return e.err.Error() }
func (e signFailure) Unwrap() error { return e.err }

func remoteFromEnv(getenv func(string) string) *remote {
	c, err := clientFromEnv(getenv, maxRemoteFetches)
	if err != nil {
		logf("remote cache off: %v", err)
		return nil
	}
	if c == nil {
		return nil
	}
	r := &remote{client: c, budget: maxSeedBytes, flights: map[string]*flight{}}
	r.signer = newBatcher(maxSignCalls, maxSignKeys, r.signGets)
	return r
}

func (r *remote) start(s *store) {
	r.store = s
	r.ctx, r.stop = context.WithCancel(context.Background())
	r.ready = make(chan struct{})
	r.workers.Go(func() {
		r.loadIndex()
		close(r.ready)
		if r.index != nil {
			r.seed()
		}
	})
}

func (r *remote) close() {
	r.stop()
	done := make(chan struct{})
	go func() {
		r.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(stopWait):
	}
}

func (r *remote) signGets(keys []string) (map[string]string, error) {
	answer, err := r.client.sign(signRequest{Get: keys})
	if err != nil {
		return nil, signFailure{err}
	}
	return answer.Get, nil
}

func (r *remote) loadIndex() {
	text, err := r.readEntry(indexActionID)
	var e entry
	if err == nil {
		e, err = parseEntry(text)
	}
	if err == nil && e.size > maxIndexBytes {
		err = fmt.Errorf("the index has %d bytes, over %d", e.size, maxIndexBytes)
	}
	var data []byte
	if err == nil {
		data, err = r.readIndex(e)
	}
	r.record(err)
	if err != nil {
		return
	}
	r.index = map[string]entry{}
	for line := range strings.SplitSeq(string(data), "\n") {
		record, err := parseJournalRecord(line)
		if err != nil || record.actionID == indexActionID {
			continue
		}
		if _, seen := r.index[record.actionID]; seen || len(r.order) >= maxIndexRecords {
			continue
		}
		r.index[record.actionID] = record.entry
		r.order = append(r.order, record)
	}
}

func (r *remote) readEntry(actionID string) (string, error) {
	key := "a/" + actionID
	signedURL, err := r.signer.url(key)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(r.ctx, entryTimeout)
	defer cancel()
	body, err := r.get(ctx, key, signedURL)
	if err != nil {
		return "", err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, maxEntryBytes))
	return string(data), err
}

func (r *remote) readIndex(e entry) ([]byte, error) {
	var buf bytes.Buffer
	err := r.readObject(e, &buf)
	return buf.Bytes(), err
}

func (r *remote) readObject(e entry, dst io.Writer) error {
	key := "o/" + e.outputID
	signedURL, err := r.signer.url(key)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.ctx, objectTimeout(e.size))
	defer cancel()
	body, err := r.get(ctx, key, signedURL)
	if err != nil {
		return err
	}
	defer body.Close()
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, sum), io.LimitReader(body, e.size+1))
	switch {
	case err != nil:
		return fmt.Errorf("%s: %w", key, err)
	case n != e.size:
		return fmt.Errorf("object %s has %d bytes, want %d", e.outputID, n, e.size)
	case hex.EncodeToString(sum.Sum(nil)) != e.outputID:
		return fmt.Errorf("object %s does not match its sha256", e.outputID)
	}
	return nil
}

func objectTimeout(size int64) time.Duration {
	return bodyTimeout + time.Duration(size/minBodyRate)*time.Second
}

func (r *remote) fetch(actionID string) (entry, string, bool) {
	select {
	case <-r.ready:
	case <-time.After(indexWait):
		return entry{}, "", false
	}
	e, ok := r.index[actionID]
	if !ok || r.disabled.Load() {
		return entry{}, "", false
	}
	path, err := r.object(e)
	if err == nil {
		err = r.store.writeEntry(actionID, e)
	}
	if err != nil {
		return entry{}, "", false
	}
	return e, path, true
}

func (r *remote) object(e entry) (string, error) {
	if path, ok := r.store.object(e.outputID, e.size); ok {
		return path, nil
	}
	r.mu.Lock()
	f, running := r.flights[e.outputID]
	if !running {
		f = &flight{done: make(chan struct{})}
		r.flights[e.outputID] = f
	}
	r.mu.Unlock()
	if running {
		<-f.done
		return f.path, f.err
	}
	f.path, f.err = r.download(e)
	r.record(f.err)
	r.mu.Lock()
	delete(r.flights, e.outputID)
	r.mu.Unlock()
	close(f.done)
	return f.path, f.err
}

func (r *remote) download(e entry) (string, error) {
	if r.disabled.Load() {
		return "", errors.New("the remote cache is off")
	}
	f, err := r.store.createTemp()
	if err != nil {
		return "", err
	}
	err = r.readObject(e, f)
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
	return r.store.commitObject(f.Name(), e.outputID, e.size)
}

func (r *remote) seed() {
	start := time.Now()
	slots := make(chan struct{}, maxRemoteFetches)
	var wg sync.WaitGroup
	var seeded, total atomic.Int64
	budget := r.budget
	for _, record := range r.order {
		if record.entry.size > budget || r.store.has(record.actionID) {
			continue
		}
		budget -= record.entry.size
		select {
		case slots <- struct{}{}:
		case <-r.ctx.Done():
		}
		if r.ctx.Err() != nil || r.disabled.Load() {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			if r.store.has(record.actionID) {
				return
			}
			if _, err := r.object(record.entry); err != nil {
				return
			}
			if r.store.seedEntry(record.actionID, record.entry, time.Now().Add(-seedAge)) == nil {
				seeded.Add(1)
				total.Add(record.entry.size)
			}
		})
	}
	wg.Wait()
	if r.ctx.Err() != nil || r.disabled.Load() {
		return
	}
	if err := r.store.markSeeded(); err != nil {
		logf("seed: %v", err)
		return
	}
	logf("seeded=%d bytes=%d seconds=%.2f", seeded.Load(), total.Load(), time.Since(start).Seconds())
}

func (r *remote) get(ctx context.Context, key, signedURL string) (io.ReadCloser, error) {
	body, err := r.client.get(ctx, signedURL)
	switch {
	case err == nil:
		return body, nil
	case errors.Is(err, errNotFound):
		return nil, err
	default:
		return nil, fmt.Errorf("%s: %w", key, err)
	}
}

func (r *remote) record(err error) {
	switch {
	case err == nil, errors.Is(err, errNotFound):
		r.failures.Store(0)
	case errors.Is(err, context.Canceled), r.ctx.Err() != nil:
	case errors.Is(err, errCacheOff):
		r.disable("the build cache answered that it is off")
	case errors.Is(err, errForbidden):
		r.disable("the build cache refused access")
	default:
		if r.failures.Add(1) >= maxRemoteFailures {
			r.disable(fmt.Sprintf("%d consecutive errors, last: %v", maxRemoteFailures, err))
		}
	}
}

func (r *remote) disable(reason string) {
	if r.disabled.CompareAndSwap(false, true) {
		logf("remote cache disabled after %s", reason)
	}
}
