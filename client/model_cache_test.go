package client

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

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

// waitForWaiters returns once n calls wait for the read of key.
func waitForWaiters(t *testing.T, cache *modelCache[string], key modelCacheKey, n int) {
	t.Helper()
	for {
		cache.mu.Lock()
		pending := cache.reads[key]
		waiting := pending != nil && pending.waiters == n
		cache.mu.Unlock()
		if waiting {
			return
		}
		runtime.Gosched()
	}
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
	waitForWaiters(t, cache, testModelKey, callers)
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
	waitForWaiters(t, cache, testModelKey, 2)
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
	waitForWaiters(t, cache, testModelKey, 2)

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

func TestModelCache_LastWaiterLeavingCancelsTheRead(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize)
	// This read ignores its release channel and succeeds once it's cancelled, to show that
	// an abandoned read's result is dropped even when it succeeds.
	readEnded := make(chan struct{})
	abandoned := func(ctx context.Context) (string, error) {
		<-ctx.Done()
		defer close(readEnded)
		return "stale", nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	leaving := lookupAsync(ctx, cache, testModelKey, abandoned)
	waitForWaiters(t, cache, testModelKey, 1)
	cancel()

	got := <-leaving
	assert.ErrorIs(t, got.err, context.Canceled)
	<-readEnded

	// The next call reads again instead of joining the cancelled read or using its result.
	fresh := &testModelReader{value: "fresh"}
	value, hit, err := cache.lookup(context.Background(), testModelKey, fresh.read)
	require.NoError(t, err)
	assert.False(t, hit)
	assert.Equal(t, "fresh", value)
	assert.Equal(t, int32(1), fresh.calls.Load())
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
