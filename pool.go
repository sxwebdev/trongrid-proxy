package main

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
)

type key struct {
	value   string
	readyAt time.Time
	dead    bool
}

// pool hands out keys round-robin, skipping those that are rate limited or
// rejected by TronGrid.
type pool struct {
	mu       sync.Mutex
	keys     []*key
	next     int
	interval time.Duration // between two requests with one key
}

// newPool starts from a random key: every run of the CLI is a new process, and
// with a fixed start all of them would burn the first key.
func newPool(values []string, rps int) *pool {
	p := &pool{interval: time.Second / time.Duration(rps)}
	for _, v := range values {
		p.keys = append(p.keys, &key{value: v})
	}
	if len(p.keys) > 0 {
		p.next = rand.IntN(len(p.keys))
	}
	return p
}

// acquire waits for the next usable key.
func (p *pool) acquire(ctx context.Context) (*key, error) {
	for {
		k, readyAt := p.take()
		if k != nil {
			return k, nil
		}
		if readyAt.IsZero() {
			return nil, errNoUsableKeys
		}
		if deadline, ok := ctx.Deadline(); ok && deadline.Before(readyAt) {
			return nil, context.DeadlineExceeded // no key comes back in time
		}
		if err := sleep(ctx, time.Until(readyAt)); err != nil {
			return nil, err
		}
	}
}

// take returns a ready key, or the moment the earliest one becomes ready. Both
// are zero when no keys are left.
func (p *pool) take() (*key, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	var earliest time.Time
	for i := range p.keys {
		idx := (p.next + i) % len(p.keys)
		k := p.keys[idx]
		if k.dead {
			continue
		}
		if !k.readyAt.After(now) {
			k.readyAt = now.Add(p.interval)
			p.next = idx + 1
			return k, time.Time{}
		}
		if earliest.IsZero() || k.readyAt.Before(earliest) {
			earliest = k.readyAt
		}
	}
	return nil, earliest
}

// suspend takes the key out of rotation for d.
func (p *pool) suspend(k *key, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if until := time.Now().Add(d); until.After(k.readyAt) {
		k.readyAt = until
	}
}

// kill takes the key out of rotation for good.
func (p *pool) kill(k *key) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k.dead = true
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
