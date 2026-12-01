package main

import (
	"fmt"
	"slices"
	"sync"
)

type signWaiter struct {
	key  string
	done chan signResult
}

type signResult struct {
	url string
	err error
}

type batcher struct {
	sign     func([]string) (map[string]string, error)
	maxCalls int
	maxKeys  int
	mu       sync.Mutex
	queue    []signWaiter
	calls    int
}

func newBatcher(maxCalls, maxKeys int, sign func([]string) (map[string]string, error)) *batcher {
	return &batcher{sign: sign, maxCalls: maxCalls, maxKeys: maxKeys}
}

func (b *batcher) url(key string) (string, error) {
	done := make(chan signResult, 1)
	b.mu.Lock()
	b.queue = append(b.queue, signWaiter{key: key, done: done})
	b.mu.Unlock()
	b.flush()
	result := <-done
	return result.url, result.err
}

func (b *batcher) flush() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.calls < b.maxCalls && len(b.queue) > 0 {
		n := min(len(b.queue), b.maxKeys)
		batch := slices.Clone(b.queue[:n])
		b.queue = b.queue[n:]
		b.calls++
		go b.run(batch)
	}
}

func (b *batcher) run(batch []signWaiter) {
	keys := make([]string, 0, len(batch))
	for _, w := range batch {
		if !slices.Contains(keys, w.key) {
			keys = append(keys, w.key)
		}
	}
	urls, err := b.sign(keys)
	for _, w := range batch {
		result := signResult{err: err}
		if err == nil {
			if signed, ok := urls[w.key]; ok {
				result.url = signed
			} else {
				result.err = fmt.Errorf("%s was not signed", w.key)
			}
		}
		w.done <- result
	}
	b.mu.Lock()
	b.calls--
	b.mu.Unlock()
	b.flush()
}
