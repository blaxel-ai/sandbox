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
	maxSignCalls      = 4
	maxEntryBytes     = 1 << 10
)

type remote struct {
	client   *client
	signer   *batcher
	slots    chan struct{}
	failures atomic.Int32
	denials  atomic.Int32
	disabled atomic.Bool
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
	r := &remote{client: c, slots: make(chan struct{}, maxRemoteFetches)}
	r.signer = newBatcher(maxSignCalls, maxSignKeys, r.signGets)
	return r
}

func (r *remote) signGets(keys []string) (map[string]string, error) {
	answer, err := r.client.sign(signRequest{Get: keys})
	if err != nil {
		r.record(err)
		return nil, signFailure{err}
	}
	return answer.Get, nil
}

func (r *remote) fetch(actionID string, s *store) (entry, string, bool) {
	r.slots <- struct{}{}
	defer func() { <-r.slots }()
	if r.disabled.Load() {
		return entry{}, "", false
	}
	e, path, err := r.download(actionID, s)
	var signErr signFailure
	if !errors.As(err, &signErr) {
		r.record(err)
	}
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
	key := "a/" + actionID
	signedURL, err := r.signer.url(key)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), entryTimeout)
	defer cancel()
	body, err := r.get(ctx, key, signedURL)
	if err != nil {
		return "", err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, maxEntryBytes))
	return string(data), err
}

func (r *remote) downloadObject(e entry, s *store) (string, error) {
	key := "o/" + e.outputID
	signedURL, err := r.signer.url(key)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), bodyTimeout)
	defer cancel()
	body, err := r.get(ctx, key, signedURL)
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

func (r *remote) get(ctx context.Context, key, signedURL string) (io.ReadCloser, error) {
	body, err := r.client.get(ctx, signedURL)
	switch {
	case err == nil:
		r.denials.Store(0)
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
	case errors.Is(err, errCacheOff):
		r.disable("the build cache answered that it is off")
	case errors.Is(err, errForbidden):
		r.failures.Store(0)
		if r.denials.Add(1) >= maxRemoteDenials {
			r.disable(fmt.Sprintf("%d access denied answers in a row", maxRemoteDenials))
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
