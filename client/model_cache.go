package client

import (
	"container/list"
	_context "context"
	"fmt"
	"sync"
	"time"
)

// modelCacheSize is how many models a client keeps. Apps rarely use more than a few.
const modelCacheSize = 32

// maxModelReadFailures caps how many failed reads a client remembers.
const maxModelReadFailures = 1000

// modelReadTimeout bounds a model read's HTTP request, since calls don't cancel it. A token
// source that stalls ignores it.
const modelReadTimeout = 10 * time.Second

// modelCacheKey identifies a model. Model IDs are unique per store, so the key has both.
type modelCacheKey struct {
	storeId              string
	authorizationModelId string
}

// modelReadKey identifies a read. Calls share one only if they send the same Authorization
// header, so one call's credentials can't fail another call.
type modelReadKey struct {
	modelCacheKey
	authorization string
}

// modelCache keeps what BatchCheck's MergeEquivalentChecks needs from each authorization
// model a client reads. A model never changes once it's written, so nothing goes stale.
// The least recently used model is dropped first.
//
// Calls with the same read key share one read, which goes on even if they all stop waiting.
// A failed read is remembered for failureTTL(err), and calls get its error meanwhile.
type modelCache[V any] struct {
	mu         sync.Mutex
	capacity   int
	order      *list.List // of *modelCacheEntry[V], most recently used first
	entries    map[modelCacheKey]*list.Element
	reads      map[modelReadKey]*modelRead[V]
	failures   map[modelReadKey]modelReadFailure
	failureTTL func(error) time.Duration
	now        func() time.Time
}

type modelCacheEntry[V any] struct {
	key   modelCacheKey
	value V
}

// modelRead is a read in flight. value and err are set before done is closed.
type modelRead[V any] struct {
	done  chan struct{}
	value V
	err   error
}

// modelReadFailure is a failed read that calls get, without reading, until it expires.
type modelReadFailure struct {
	err     error
	expires time.Time
}

// modelReader reads a model and returns what the cache keeps for it.
type modelReader[V any] func(ctx _context.Context) (V, error)

// newModelCache returns a cache of up to capacity models. failureTTL says how long to
// remember a failed read; 0 doesn't remember it.
func newModelCache[V any](capacity int, failureTTL func(error) time.Duration) *modelCache[V] {
	return &modelCache[V]{
		capacity:   capacity,
		order:      list.New(),
		entries:    make(map[modelCacheKey]*list.Element),
		reads:      make(map[modelReadKey]*modelRead[V]),
		failures:   make(map[modelReadKey]modelReadFailure),
		failureTTL: failureTTL,
		now:        time.Now,
	}
}

// lookup returns the key's cached model, or reads it with read. hit is true only if it was
// cached, and started only if this call started the read. A call whose context ends first
// gets the context's error, and the read goes on.
//
// A nil cache reads every time, so a client that wasn't built with NewSdkClient still works.
func (c *modelCache[V]) lookup(ctx _context.Context, key modelReadKey, read modelReader[V]) (value V, hit, started bool, err error) {
	if c == nil {
		value, err = read(ctx)
		return value, false, true, err
	}

	c.mu.Lock()
	if value, ok := c.cachedLocked(key.modelCacheKey); ok {
		c.mu.Unlock()
		return value, true, false, nil
	}
	if failure, ok := c.failures[key]; ok {
		if c.now().Before(failure.expires) {
			c.mu.Unlock()
			return value, false, false, failure.err
		}
		delete(c.failures, key)
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return value, false, false, err
	}
	pending, joined := c.reads[key]
	if !joined {
		pending = c.startReadLocked(ctx, key, read)
	}
	c.mu.Unlock()

	select {
	case <-pending.done:
		return pending.value, false, !joined, pending.err
	case <-ctx.Done():
		return value, false, !joined, ctx.Err()
	}
}

func (c *modelCache[V]) cachedLocked(key modelCacheKey) (V, bool) {
	element, ok := c.entries[key]
	if !ok {
		var zero V
		return zero, false
	}
	c.order.MoveToFront(element)
	return element.Value.(*modelCacheEntry[V]).value, true
}

// startReadLocked starts a read that ignores the caller's cancellation but keeps its
// values, like a trace.
func (c *modelCache[V]) startReadLocked(ctx _context.Context, key modelReadKey, read modelReader[V]) *modelRead[V] {
	readCtx, cancel := _context.WithTimeout(_context.WithoutCancel(ctx), modelReadTimeout)
	pending := &modelRead[V]{done: make(chan struct{})}
	c.reads[key] = pending
	go func() {
		defer cancel()
		c.run(readCtx, key, pending, read)
	}()
	return pending
}

func (c *modelCache[V]) run(ctx _context.Context, key modelReadKey, pending *modelRead[V], read modelReader[V]) {
	value, err := safeRead(ctx, read)

	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.reads, key)
	if err == nil {
		c.forgetFailuresLocked(key.modelCacheKey)
		c.storeLocked(key.modelCacheKey, value)
	} else if ttl := c.failureTTL(err); ttl > 0 {
		c.rememberFailureLocked(key, err, ttl)
	}
	pending.value, pending.err = value, err
	close(pending.done)
}

// safeRead turns a panic in read into an error. Nothing else would recover it, since read
// runs on its own goroutine.
func safeRead[V any](ctx _context.Context, read modelReader[V]) (value V, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = FgaMergeEquivalentChecksError{error: fmt.Sprintf("model read panicked: %v", recovered)}
		}
	}()
	return read(ctx)
}

// storeLocked adds a model. Reads with other Authorization headers can run at the same
// time, so another one may have added it already.
func (c *modelCache[V]) storeLocked(key modelCacheKey, value V) {
	if element, ok := c.entries[key]; ok {
		c.order.MoveToFront(element)
		return
	}
	c.entries[key] = c.order.PushFront(&modelCacheEntry[V]{key: key, value: value})
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*modelCacheEntry[V]).key)
	}
}

// forgetFailuresLocked drops the model's failures, whatever their headers: the model is
// cached now, so they don't apply.
func (c *modelCache[V]) forgetFailuresLocked(key modelCacheKey) {
	for other := range c.failures {
		if other.modelCacheKey == key {
			delete(c.failures, other)
		}
	}
}

// rememberFailureLocked keeps a failed read for ttl. If the map is full, it drops the failures
// that expired first, and doesn't keep this one if it's still full.
func (c *modelCache[V]) rememberFailureLocked(key modelReadKey, err error, ttl time.Duration) {
	now := c.now()
	if len(c.failures) >= maxModelReadFailures {
		for other, failure := range c.failures {
			if !now.Before(failure.expires) {
				delete(c.failures, other)
			}
		}
		if len(c.failures) >= maxModelReadFailures {
			return
		}
	}
	c.failures[key] = modelReadFailure{err: err, expires: now.Add(ttl)}
}
