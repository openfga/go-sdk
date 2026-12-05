package client

import (
	"context"
	"errors"
	"net/url"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testModelKey = modelCacheKey{storeId: "01GXSB9YR785C4FYS3C0RTG7B2", authorizationModelId: "01GXSA8YR785C4FYS3C0RTG7B1"}

// testModelReader counts reads. If release is set, a read waits for it (or for its
// context to end). If started is set, a read sends its context there first.
type testModelReader struct {
	calls   atomic.Int32
	started chan context.Context
	release chan struct{}
	value   string
	err     error
}

func (r *testModelReader) read(ctx context.Context) (string, error) {
	r.calls.Add(1)
	if r.started != nil {
		r.started <- ctx
	}
	if r.release != nil {
		select {
		case <-r.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return r.value, r.err
}

type lookupResult struct {
	value string
	hit   bool
	err   error
}

func lookupAsync(ctx context.Context, cache *modelCache[string], key modelCacheKey, read modelReader[string]) <-chan lookupResult {
	result := make(chan lookupResult, 1)
	go func() {
		value, hit, err := cache.lookup(ctx, key, read)
		result <- lookupResult{value: value, hit: hit, err: err}
	}()
	return result
}

func TestModelCache_ParallelLookupsShareOneRead(t *testing.T) {
	t.Parallel()

	const callers = 50
	cache := newModelCache[string](modelCacheSize)
	reader := &testModelReader{release: make(chan struct{}), value: "aliases"}

	results := make([]<-chan lookupResult, callers)
	for i := range results {
		results[i] = lookupAsync(context.Background(), cache, testModelKey, reader.read)
	}
	waitForModelReadWaiters(t, cache, testModelKey, callers)
	close(reader.release)

	for _, result := range results {
		got := <-result
		require.NoError(t, got.err)
		assert.Equal(t, "aliases", got.value)
		// Waiting for a read in flight is a miss.
		assert.False(t, got.hit)
	}
	assert.Equal(t, int32(1), reader.calls.Load())

	value, hit, err := cache.lookup(context.Background(), testModelKey, reader.read)
	require.NoError(t, err)
	assert.True(t, hit)
	assert.Equal(t, "aliases", value)
	assert.Equal(t, int32(1), reader.calls.Load())
}

func TestModelCache_EveryWaiterGetsTheError(t *testing.T) {
	t.Parallel()

	readErr := errors.New("read failed")
	cache := newModelCache[string](modelCacheSize)
	reader := &testModelReader{release: make(chan struct{}), err: readErr}

	first := lookupAsync(context.Background(), cache, testModelKey, reader.read)
	second := lookupAsync(context.Background(), cache, testModelKey, reader.read)
	waitForModelReadWaiters(t, cache, testModelKey, 2)
	close(reader.release)

	for _, result := range []<-chan lookupResult{first, second} {
		got := <-result
		assert.ErrorIs(t, got.err, readErr)
		assert.False(t, got.hit)
	}
	assert.Equal(t, int32(1), reader.calls.Load())
}

func TestModelCache_FailuresAreNotCached(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize)
	failing := &testModelReader{err: errors.New("429")}

	_, hit, err := cache.lookup(context.Background(), testModelKey, failing.read)
	require.Error(t, err)
	assert.False(t, hit)

	working := &testModelReader{value: "aliases"}
	value, hit, err := cache.lookup(context.Background(), testModelKey, working.read)
	require.NoError(t, err)
	assert.False(t, hit)
	assert.Equal(t, "aliases", value)
	assert.Equal(t, int32(1), working.calls.Load())

	value, hit, err = cache.lookup(context.Background(), testModelKey, working.read)
	require.NoError(t, err)
	assert.True(t, hit)
	assert.Equal(t, "aliases", value)
	assert.Equal(t, int32(1), working.calls.Load())
}

func TestModelCache_CancelledWaiterLeavesTheReadToOthers(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize)
	reader := &testModelReader{started: make(chan context.Context, 1), release: make(chan struct{}), value: "aliases"}

	ctx, cancel := context.WithCancel(context.Background())
	leaving := lookupAsync(ctx, cache, testModelKey, reader.read)
	readCtx := <-reader.started
	staying := lookupAsync(context.Background(), cache, testModelKey, reader.read)
	waitForModelReadWaiters(t, cache, testModelKey, 2)

	cancel()
	got := <-leaving
	assert.ErrorIs(t, got.err, context.Canceled)
	assert.False(t, got.hit)
	// The read goes on for the call still waiting.
	require.NoError(t, readCtx.Err())

	close(reader.release)
	got = <-staying
	require.NoError(t, got.err)
	assert.Equal(t, "aliases", got.value)

	_, hit, err := cache.lookup(context.Background(), testModelKey, reader.read)
	require.NoError(t, err)
	assert.True(t, hit)
	assert.Equal(t, int32(1), reader.calls.Load())
}

// waitForNoRead returns once no read of key is registered, or fails the test after 10
// seconds.
func waitForNoRead(t *testing.T, cache *modelCache[string], key modelCacheKey) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		cache.mu.Lock()
		_, reading := cache.reads[key]
		cache.mu.Unlock()
		if !reading {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the read of %v is still registered", key)
		}
		runtime.Gosched()
	}
}

func TestModelCache_LastWaiterLeavingCancelsTheRead(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize)
	reads := &testModelReader{release: make(chan struct{})} // never released: only cancelling ends it

	ctx, cancel := context.WithCancel(context.Background())
	leaving := lookupAsync(ctx, cache, testModelKey, reads.read)
	waitForModelReadWaiters(t, cache, testModelKey, 1)
	cancel()

	got := <-leaving
	assert.ErrorIs(t, got.err, context.Canceled)
	waitForNoRead(t, cache, testModelKey)

	// The cancelled read failed, so the next call reads again.
	fresh := &testModelReader{value: "fresh"}
	value, hit, err := cache.lookup(context.Background(), testModelKey, fresh.read)
	require.NoError(t, err)
	assert.False(t, hit)
	assert.Equal(t, "fresh", value)
	assert.Equal(t, int32(1), reads.calls.Load())
	assert.Equal(t, int32(1), fresh.calls.Load())
}

// stalledRead makes reads that don't watch their context until release is closed, like a
// token request made with the credentials' context. Each read counts itself in calls, and
// started is closed once one has.
type stalledRead struct {
	calls     atomic.Int32
	started   chan struct{}
	startOnce sync.Once
	release   chan struct{}
}

func newStalledRead() *stalledRead {
	return &stalledRead{started: make(chan struct{}), release: make(chan struct{})}
}

func (r *stalledRead) stall() {
	r.calls.Add(1)
	r.startOnce.Do(func() { close(r.started) })
	<-r.release
}

// returning is a read that returns value and err once released, whether or not its context
// has ended: it failed or succeeded on its own.
func (r *stalledRead) returning(value string, err error) modelReader[string] {
	return func(context.Context) (string, error) {
		r.stall()
		return value, err
	}
}

// thenSending is a read that, once released, sends a request with its context, like the
// model read once it has a token. The request fails if the context has ended.
func (r *stalledRead) thenSending(value string) modelReader[string] {
	return func(ctx context.Context) (string, error) {
		r.stall()
		if err := ctx.Err(); err != nil {
			return "", &url.Error{Op: "Get", URL: "https://fga.example/stores/s/authorization-models/m", Err: err}
		}
		return value, nil
	}
}

func TestModelCache_OneReadPerModelUntilItReturns(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize)
	stalled := newStalledRead()
	read := stalled.thenSending("aliases")

	// Calls that give up don't each leave a read behind: they wait for the one in flight.
	for range 5 {
		ctx, cancel := context.WithCancel(context.Background())
		leaving := lookupAsync(ctx, cache, testModelKey, read)
		waitForModelReadWaiters(t, cache, testModelKey, 1)
		cancel()
		assert.ErrorIs(t, (<-leaving).err, context.Canceled)
	}
	<-stalled.started
	assert.Equal(t, int32(1), stalled.calls.Load())

	// A call that comes in after every caller left waits for that read. The read fails
	// because it was cancelled, so the call gets errReadCancelled, not a context error it
	// didn't cause.
	joined := lookupAsync(context.Background(), cache, testModelKey, read)
	waitForModelReadWaiters(t, cache, testModelKey, 1)
	close(stalled.release)
	got := <-joined
	assert.ErrorIs(t, got.err, errReadCancelled)
	assert.NotErrorIs(t, got.err, context.Canceled)
	assert.Equal(t, int32(1), stalled.calls.Load())

	// The failure isn't kept: the next call reads again.
	fresh := &testModelReader{value: "fresh"}
	value, _, err := cache.lookup(context.Background(), testModelKey, fresh.read)
	require.NoError(t, err)
	assert.Equal(t, "fresh", value)
}

func TestModelCache_AReadThatFailsOnItsOwnKeepsItsErrorAfterEveryCallerLeft(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize)
	stalled := newStalledRead()
	readErr := errors.New("401")
	read := stalled.returning("", readErr)

	ctx, cancel := context.WithCancel(context.Background())
	leaving := lookupAsync(ctx, cache, testModelKey, read)
	<-stalled.started
	cancel()
	assert.ErrorIs(t, (<-leaving).err, context.Canceled)

	// The cancellation didn't cause the failure, so a call that comes in before the read
	// returns gets the read's own error.
	joined := lookupAsync(context.Background(), cache, testModelKey, read)
	waitForModelReadWaiters(t, cache, testModelKey, 1)
	close(stalled.release)
	got := <-joined
	assert.ErrorIs(t, got.err, readErr)
	assert.NotErrorIs(t, got.err, errReadCancelled)
	assert.Equal(t, int32(1), stalled.calls.Load())
}

func TestModelCache_ACancelledReadThatSucceedsIsKept(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize)
	stalled := newStalledRead()

	ctx, cancel := context.WithCancel(context.Background())
	leaving := lookupAsync(ctx, cache, testModelKey, stalled.returning("late", nil))
	waitForModelReadWaiters(t, cache, testModelKey, 1)
	cancel()
	assert.ErrorIs(t, (<-leaving).err, context.Canceled)

	close(stalled.release)
	waitForNoRead(t, cache, testModelKey)

	value, hit, err := cache.lookup(context.Background(), testModelKey, (&testModelReader{}).read)
	require.NoError(t, err)
	assert.True(t, hit, "a model is the same whoever asked for it, so a late success is kept")
	assert.Equal(t, "late", value)
	assert.Equal(t, int32(1), stalled.calls.Load())
}

func TestModelCache_DoesNotReadForACancelledContext(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize)
	reader := &testModelReader{value: "aliases"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, hit, err := cache.lookup(ctx, testModelKey, reader.read)
	assert.ErrorIs(t, err, context.Canceled)
	assert.False(t, hit)
	assert.Equal(t, int32(0), reader.calls.Load())
}

func TestModelCache_CachedValueIgnoresCancelledContext(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize)
	reader := &testModelReader{value: "aliases"}
	_, _, err := cache.lookup(context.Background(), testModelKey, reader.read)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	value, hit, err := cache.lookup(ctx, testModelKey, reader.read)
	require.NoError(t, err)
	assert.True(t, hit)
	assert.Equal(t, "aliases", value)
}

func TestModelCache_ReadPanicIsAnError(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize)
	panicking := func(context.Context) (string, error) { panic("bad model") }

	_, hit, err := cache.lookup(context.Background(), testModelKey, panicking)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad model")
	assert.False(t, hit)

	reader := &testModelReader{value: "aliases"}
	value, hit, err := cache.lookup(context.Background(), testModelKey, reader.read)
	require.NoError(t, err)
	assert.False(t, hit)
	assert.Equal(t, "aliases", value)
}

func TestModelCache_EvictsLeastRecentlyUsed(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](2)
	reads := map[string]int{}
	var mu sync.Mutex
	lookup := func(modelId string) bool {
		t.Helper()
		key := modelCacheKey{storeId: testModelKey.storeId, authorizationModelId: modelId}
		value, hit, err := cache.lookup(context.Background(), key, func(context.Context) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			reads[modelId]++
			return modelId, nil
		})
		require.NoError(t, err)
		require.Equal(t, modelId, value)
		return hit
	}

	assert.False(t, lookup("a"))
	assert.False(t, lookup("b"))
	assert.True(t, lookup("a"))  // a is now the most recently used
	assert.False(t, lookup("c")) // evicts b
	assert.True(t, lookup("a"))
	assert.True(t, lookup("c"))
	assert.False(t, lookup("b")) // read again, evicts a
	assert.False(t, lookup("a"))

	assert.Equal(t, map[string]int{"a": 2, "b": 2, "c": 1}, reads)
	assert.Equal(t, 2, cache.order.Len())
	assert.Len(t, cache.entries, 2)
}

func TestModelCache_DefaultSizeIs32(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize)
	reader := &testModelReader{value: "aliases"}
	for i := range 33 {
		key := modelCacheKey{storeId: testModelKey.storeId, authorizationModelId: string(rune('A' + i))}
		_, _, err := cache.lookup(context.Background(), key, reader.read)
		require.NoError(t, err)
	}

	assert.Equal(t, 32, cache.order.Len())
	first := modelCacheKey{storeId: testModelKey.storeId, authorizationModelId: "A"}
	_, hit, err := cache.lookup(context.Background(), first, reader.read)
	require.NoError(t, err)
	assert.False(t, hit, "the least recently used model was dropped")
}

func TestModelCache_KeysOnStoreAndModel(t *testing.T) {
	t.Parallel()

	const (
		storeA = "01GXSB9YR785C4FYS3C0RTG7B2"
		storeB = "01GXSB9YR785C4FYS3C0RTG7B3"
		modelA = "01GXSA8YR785C4FYS3C0RTG7B1"
		modelB = "01GXSA8YR785C4FYS3C0RTG7B4"
	)
	cache := newModelCache[string](modelCacheSize)
	keys := []modelCacheKey{
		{storeId: storeA, authorizationModelId: modelA},
		{storeId: storeB, authorizationModelId: modelA}, // two stores, same model ID
		{storeId: storeA, authorizationModelId: modelB}, // same store, two models
	}

	for _, key := range keys {
		value, hit, err := cache.lookup(context.Background(), key, func(context.Context) (string, error) {
			return key.storeId + "/" + key.authorizationModelId, nil
		})
		require.NoError(t, err)
		assert.False(t, hit, "%v", key)
		assert.Equal(t, key.storeId+"/"+key.authorizationModelId, value)
	}
	for _, key := range keys {
		value, hit, err := cache.lookup(context.Background(), key, func(context.Context) (string, error) {
			return "", errors.New("should be cached")
		})
		require.NoError(t, err)
		assert.True(t, hit, "%v", key)
		assert.Equal(t, key.storeId+"/"+key.authorizationModelId, value)
	}
}

func TestModelCache_NilCacheReadsEveryTime(t *testing.T) {
	t.Parallel()

	var cache *modelCache[string]
	reader := &testModelReader{value: "aliases"}

	for range 2 {
		value, hit, err := cache.lookup(context.Background(), testModelKey, reader.read)
		require.NoError(t, err)
		assert.False(t, hit)
		assert.Equal(t, "aliases", value)
	}
	assert.Equal(t, int32(2), reader.calls.Load())
}
