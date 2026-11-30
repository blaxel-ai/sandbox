package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"
)

const (
	entryTimeout      = 3 * time.Second
	bodyTimeout       = 15 * time.Second
	maxRemoteFailures = 5
	maxRemoteDenials  = 64
	maxRemoteFetches  = 32
	maxEntryBytes     = 1 << 10
)

type remote struct {
	bucket   *bucket
	slots    chan struct{}
	failures atomic.Int32
	denials  atomic.Int32
	disabled atomic.Bool
}

func remoteFromEnv(getenv func(string) string) *remote {
	config := bucketConfigFromEnv(getenv)
	if !config.complete() {
		return nil
	}
	return &remote{
		bucket: newBucket(config, maxRemoteFetches),
		slots:  make(chan struct{}, maxRemoteFetches),
	}
}

func (r *remote) fetch(actionID string, s *store) (entry, string, bool) {
	r.slots <- struct{}{}
	defer func() { <-r.slots }()
	if r.disabled.Load() {
		return entry{}, "", false
	}
	e, path, err := r.download(actionID, s)
	r.record(err)
	if err != nil {
		return entry{}, "", false
	}
	return e, path, true
}

func (r *remote) download(actionID string, s *store) (entry, string, error) {
	text, err := r.readEntry(actionID)
	if err != nil {
		return entry{}, "", err
	}
	e, err := parseEntry(text)
	if err != nil {
		return entry{}, "", err
	}
	path, ok := s.object(e.outputID, e.size)
	if ok {
		s.markUsed(path)
	} else if path, err = r.downloadObject(e, s); err != nil {
		return entry{}, "", err
	}
	if err := s.writeEntry(actionID, e); err != nil {
		return entry{}, "", err
	}
	return e, path, nil
}

func (r *remote) readEntry(actionID string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), entryTimeout)
	defer cancel()
	body, err := r.get(ctx, "a/"+actionID)
	if err != nil {
		return "", err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, maxEntryBytes))
	return string(data), err
}

func (r *remote) downloadObject(e entry, s *store) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), bodyTimeout)
	defer cancel()
	body, err := r.get(ctx, "o/"+e.outputID)
	if err != nil {
		return "", err
	}
	defer body.Close()
	f, err := s.createTemp()
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, sum), io.LimitReader(body, e.size+1))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil && n != e.size {
		err = fmt.Errorf("object %s has %d bytes, want %d", e.outputID, n, e.size)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); err == nil && got != e.outputID {
		err = fmt.Errorf("object %s has sha256 %s", e.outputID, got)
	}
	if err == nil {
		err = os.Chmod(f.Name(), objectMode)
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return s.commitObject(f.Name(), e.outputID, e.size)
}

func (r *remote) get(ctx context.Context, key string) (io.ReadCloser, error) {
	body, err := r.bucket.get(ctx, key)
	if err == nil {
		r.denials.Store(0)
	}
	return body, err
}

func (r *remote) record(err error) {
	switch {
	case err == nil, errors.Is(err, errNotFound):
		r.failures.Store(0)
	case errors.Is(err, errForbidden):
		r.failures.Store(0)
		if r.denials.Add(1) >= maxRemoteDenials {
			r.disable(fmt.Sprintf("%d consecutive access denied answers, the read credentials may have expired", maxRemoteDenials))
		}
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
