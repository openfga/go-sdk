package client

import (
	"container/list"
	_context "context"
	"errors"
	"fmt"
	"sync"
)

// modelCacheSize is how many models a client keeps. Apps rarely use more than a few.
const modelCacheSize = 32

// modelCacheKey identifies a model. Model IDs are unique per store, so the key has both.
type modelCacheKey struct {
	storeId              string
	authorizationModelId string
}

// modelCache keeps what BatchCheck's MergeEquivalentChecks needs from each authorization
// model a client reads. A model never changes once it's written, so nothing goes stale.
// Only successful reads are kept, and the least recently used model is dropped first.
//
// Calls for the same model share one read. Each call stops waiting when its own context
// ends. Once no call is waiting, the read's context is cancelled, which stops a read that
// watches its context. One that doesn't, like a token request made with the credentials'
// context, runs until it returns. Either way, a read stays registered until it returns, so
// there's at most one read per model: a call that comes in meanwhile waits for it, with its
// own context, instead of starting another.
type modelCache[V any] struct {
	mu       sync.Mutex
	capacity int
	order    *list.List // of *modelCacheEntry[V], most recently used first
	entries  map[modelCacheKey]*list.Element
	reads    map[modelCacheKey]*modelRead[V]
}

type modelCacheEntry[V any] struct {
	key   modelCacheKey
	value V
}

// modelRead is a read in flight. value and err are set before done is closed.
type modelRead[V any] struct {
	done    chan struct{}
	value   V
	err     error
	waiters int
	cancel  _context.CancelFunc
}

// errReadCancelled is what calls get from a read that failed because it was cancelled,
// which happens once no call is waiting for it. They started waiting after that and didn't
// cancel it, so they don't get a context error.
var errReadCancelled = errors.New("the model read was cancelled while no call was waiting for it")

// failedByCancel reports whether a read failed because its context was cancelled, rather
// than on its own, for example with a 401 that came before the cancellation. A request the
// cancellation cut short fails with the context's error, possibly wrapped in a *url.Error.
func failedByCancel(ctx _context.Context, err error) bool {
	return ctx.Err() != nil && errors.Is(err, ctx.Err())
}

// modelReader reads a model and returns what the cache keeps for it.
type modelReader[V any] func(ctx _context.Context) (V, error)

func newModelCache[V any](capacity int) *modelCache[V] {
	return &modelCache[V]{
		capacity: capacity,
		order:    list.New(),
		entries:  make(map[modelCacheKey]*list.Element),
		reads:    make(map[modelCacheKey]*modelRead[V]),
	}
}

// lookup returns the cached value for key, or reads it with read. hit is true only if the
// value was already cached: a call that waits for a read in flight is a miss. Every call
// still waiting when a read ends gets its result, including its error, or errReadCancelled if
// the read failed because it was cancelled. A call whose context ends first gets the
// context's error.
//
// A nil cache reads every time, so a client that wasn't built with NewSdkClient still works.
func (c *modelCache[V]) lookup(ctx _context.Context, key modelCacheKey, read modelReader[V]) (value V, hit bool, err error) {
	if c == nil {
		value, err = read(ctx)
		return value, false, err
	}

	c.mu.Lock()
	if value, ok := c.cachedLocked(key); ok {
		c.mu.Unlock()
		return value, true, nil
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return value, false, err
	}
	pending, ok := c.reads[key]
	if !ok {
		pending = c.startReadLocked(ctx, key, read)
	}
	pending.waiters++
	c.mu.Unlock()

	select {
	case <-pending.done:
		return pending.value, false, pending.err
	case <-ctx.Done():
		c.leave(pending)
		return value, false, ctx.Err()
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

// startReadLocked starts a read that outlives the caller's context, so a caller that stops
// waiting doesn't fail the read for the others.
func (c *modelCache[V]) startReadLocked(ctx _context.Context, key modelCacheKey, read modelReader[V]) *modelRead[V] {
	readCtx, cancel := _context.WithCancel(_context.WithoutCancel(ctx))
	pending := &modelRead[V]{done: make(chan struct{}), cancel: cancel}
	c.reads[key] = pending
	go func() {
		defer cancel()
		c.run(readCtx, key, pending, read)
	}()
	return pending
}

func (c *modelCache[V]) run(ctx _context.Context, key modelCacheKey, pending *modelRead[V], read modelReader[V]) {
	value, err := safeRead(ctx, read)

	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.reads, key)
	switch {
	case err == nil:
		c.storeLocked(key, value)
	case failedByCancel(ctx, err):
		// Every call that was waiting had left. Any call waiting now came in after that. A
		// read that failed on its own keeps its error, so a 401 still fails the call.
		err = errReadCancelled
	}
	pending.value, pending.err = value, err
	close(pending.done)
}

// safeRead turns a panic in read into an error. Nothing else would recover it, since read
// runs on its own goroutine.
func safeRead[V any](ctx _context.Context, read modelReader[V]) (value V, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("model read panicked: %v", recovered)
		}
	}()
	return read(ctx)
}

// leave stops waiting for a read, and cancels its context if no one else is waiting. The
// read stays registered until it returns.
func (c *modelCache[V]) leave(pending *modelRead[V]) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pending.waiters--
	if pending.waiters == 0 {
		pending.cancel()
	}
}

// storeLocked adds a model that isn't cached yet. A read starts only when the model isn't
// cached, and only one read per model runs at a time, so it can't be cached already.
func (c *modelCache[V]) storeLocked(key modelCacheKey, value V) {
	c.entries[key] = c.order.PushFront(&modelCacheEntry[V]{key: key, value: value})
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*modelCacheEntry[V]).key)
	}
}
