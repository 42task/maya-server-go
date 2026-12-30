package main

import (
	"context"
	"sync"
	"time"
)

// Share one bounded upstream refresh, including its failure, among concurrent
// requests. A disconnected caller can leave without cancelling other waiters.
type providerCache[T any] struct {
	mu      sync.Mutex
	value   T
	expiry  time.Time
	pending *providerFetch[T]
}
type providerFetch[T any] struct {
	ready   chan struct{}
	value   T
	problem any
}

func (p *providerCache[T]) get(ctx context.Context, fetch func() (T, time.Time)) T {
	p.mu.Lock()
	if p.expiry.After(time.Now()) {
		v := p.value
		p.mu.Unlock()
		return v
	}
	f := p.pending
	if f == nil {
		f = &providerFetch[T]{ready: make(chan struct{})}
		p.pending = f
		go func() {
			var until time.Time
			defer func() {
				f.problem = recover()
				p.mu.Lock()
				if f.problem == nil {
					p.value, p.expiry = f.value, until
				}
				p.pending = nil
				close(f.ready)
				p.mu.Unlock()
			}()
			f.value, until = fetch()
		}()
	}
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		panic(ctx.Err())
	case <-f.ready:
		if f.problem != nil {
			panic(f.problem)
		}
		return f.value
	}
}
