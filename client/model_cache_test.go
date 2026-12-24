package client

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	testModelKey = modelCacheKey{storeId: "01GXSB9YR785C4FYS3C0RTG7B2", authorizationModelId: "01GXSA8YR785C4FYS3C0RTG7B1"}
	testReadKey  = modelReadKey{modelCacheKey: testModelKey}
)

// rememberFor is a failure policy that remembers every failed read for ttl.
func rememberFor(ttl time.Duration) func(error) time.Duration {
	return func(error) time.Duration { return ttl }
}

// testClock is a clock that only moves when a test moves it.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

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
	value   string
	hit     bool
	started bool
	err     error
}

func lookupAsync(ctx context.Context, cache *modelCache[string], key modelReadKey, read modelReader[string]) <-chan lookupResult {
	result := make(chan lookupResult, 1)
	go func() {
		value, hit, started, err := cache.lookup(ctx, key, read)
		result <- lookupResult{value: value, hit: hit, started: started, err: err}
	}()
	return result
}

func TestModelCache_ParallelLookupsShareOneRead(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const callers = 50
		cache := newModelCache[string](modelCacheSize, rememberFor(0))
		reader := &testModelReader{release: make(chan struct{}), value: "aliases"}

		results := make([]<-chan lookupResult, callers)
		for i := range results {
			results[i] = lookupAsync(context.Background(), cache, testReadKey, reader.read)
		}
		synctest.Wait() // every caller waits for the read
		close(reader.release)

		starters := 0
		for _, result := range results {
			got := <-result
			require.NoError(t, got.err)
			assert.Equal(t, "aliases", got.value)
			// Waiting for a read in flight is a miss.
			assert.False(t, got.hit)
			if got.started {
				starters++
			}
		}
		assert.Equal(t, 1, starters, "one call started the read, the others joined it")
		assert.Equal(t, int32(1), reader.calls.Load())

		value, hit, started, err := cache.lookup(context.Background(), testReadKey, reader.read)
		require.NoError(t, err)
		assert.True(t, hit)
		assert.False(t, started)
		assert.Equal(t, "aliases", value)
		assert.Equal(t, int32(1), reader.calls.Load())
	})
}

func TestModelCache_EveryWaiterGetsTheError(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		readErr := errors.New("read failed")
		cache := newModelCache[string](modelCacheSize, rememberFor(0))
		reader := &testModelReader{release: make(chan struct{}), err: readErr}

		first := lookupAsync(context.Background(), cache, testReadKey, reader.read)
		second := lookupAsync(context.Background(), cache, testReadKey, reader.read)
		synctest.Wait()
		close(reader.release)

		for _, result := range []<-chan lookupResult{first, second} {
			got := <-result
			assert.ErrorIs(t, got.err, readErr)
			assert.False(t, got.hit)
		}
		assert.Equal(t, int32(1), reader.calls.Load())
	})
}

func TestModelCache_RemembersAFailureForItsTTL(t *testing.T) {
	t.Parallel()

	readErr := errors.New("429")
	cache := newModelCache[string](modelCacheSize, rememberFor(time.Second))
	clock := newTestClock()
	cache.now = clock.Now
	failing := &testModelReader{err: readErr}

	for i := range 2 {
		_, hit, started, err := cache.lookup(context.Background(), testReadKey, failing.read)
		assert.ErrorIs(t, err, readErr)
		assert.False(t, hit)
		assert.Equal(t, i == 0, started, "a remembered failure isn't a read this call started")
	}
	clock.Advance(time.Second - time.Nanosecond)
	_, _, _, err := cache.lookup(context.Background(), testReadKey, failing.read)
	assert.ErrorIs(t, err, readErr)
	assert.Equal(t, int32(1), failing.calls.Load(), "no read while the failure is remembered")

	// Other credentials don't share the failure.
	otherKey := modelReadKey{modelCacheKey: testModelKey, authorization: "Bearer other"}
	other := &testModelReader{err: errors.New("other")}
	_, _, _, err = cache.lookup(context.Background(), otherKey, other.read)
	assert.EqualError(t, err, "other")

	clock.Advance(time.Nanosecond)
	working := &testModelReader{value: "aliases"}
	value, hit, _, err := cache.lookup(context.Background(), testReadKey, working.read)
	require.NoError(t, err)
	assert.False(t, hit)
	assert.Equal(t, "aliases", value)
	assert.Equal(t, int32(1), working.calls.Load())
}

func TestModelCache_DoesNotRememberAFailureWithoutATTL(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize, rememberFor(0))
	failing := &testModelReader{err: errors.New("401")}

	_, hit, _, err := cache.lookup(context.Background(), testReadKey, failing.read)
	require.Error(t, err)
	assert.False(t, hit)

	working := &testModelReader{value: "aliases"}
	value, hit, _, err := cache.lookup(context.Background(), testReadKey, working.read)
	require.NoError(t, err)
	assert.False(t, hit)
	assert.Equal(t, "aliases", value)
	assert.Equal(t, int32(1), working.calls.Load())
	assert.Empty(t, cache.failures)
}

// failAs makes a lookup of key whose read fails, and returns the read's calls.
func failAs(cache *modelCache[string], key modelReadKey) int32 {
	reader := &testModelReader{err: errors.New("503")}
	_, _, _, _ = cache.lookup(context.Background(), key, reader.read)
	return reader.calls.Load()
}

func keyFor(user int) modelReadKey {
	return modelReadKey{modelCacheKey: testModelKey, authorization: fmt.Sprintf("Bearer user-%d", user)}
}

func TestModelCache_ALookupDropsAnExpiredFailure(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize, rememberFor(time.Second))
	clock := newTestClock()
	cache.now = clock.Now
	failAs(cache, testReadKey)
	clock.Advance(time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _, err := cache.lookup(ctx, testReadKey, (&testModelReader{}).read)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, cache.failures)
}

// After an outage, a successful read drops its model's failures, whatever their headers.
func TestModelCache_ASuccessfulReadDropsItsModelsFailures(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize, rememberFor(time.Second))
	clock := newTestClock()
	cache.now = clock.Now
	for user := range 100 {
		failAs(cache, keyFor(user))
	}
	otherModel := modelReadKey{modelCacheKey: modelCacheKey{storeId: testModelKey.storeId, authorizationModelId: "other"}}
	failAs(cache, otherModel)
	clock.Advance(time.Hour)

	for user := range 100 {
		_, _, _, err := cache.lookup(context.Background(), keyFor(user), (&testModelReader{value: "aliases"}).read)
		require.NoError(t, err)
	}
	assert.Len(t, cache.failures, 1)
	assert.Contains(t, cache.failures, otherModel)
}

func TestModelCache_CapsTheRememberedFailures(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize, rememberFor(time.Second))
	clock := newTestClock()
	cache.now = clock.Now
	for user := range maxModelReadFailures - 1 {
		failAs(cache, keyFor(user))
	}
	clock.Advance(time.Second) // those have expired
	late := keyFor(maxModelReadFailures)
	failAs(cache, late)
	require.Len(t, cache.failures, maxModelReadFailures)

	// The map is full, so the expired failures are dropped to keep a new one.
	extra := keyFor(maxModelReadFailures + 1)
	failAs(cache, extra)
	assert.Len(t, cache.failures, 2)
	assert.Contains(t, cache.failures, late)
	assert.Contains(t, cache.failures, extra)

	// Full of failures that haven't expired, a new one isn't kept, so the next call reads.
	for user := range maxModelReadFailures - 2 {
		failAs(cache, keyFor(maxModelReadFailures+2+user))
	}
	require.Len(t, cache.failures, maxModelReadFailures)
	overflow := keyFor(3 * maxModelReadFailures)
	failAs(cache, overflow)
	assert.Len(t, cache.failures, maxModelReadFailures)
	assert.NotContains(t, cache.failures, overflow)
	assert.Equal(t, int32(1), failAs(cache, overflow), "not remembered, so read again")
}

// waitForNoRead returns once no read of key is registered, or fails the test after 10
// seconds.
func waitForNoRead[V any](t *testing.T, cache *modelCache[V], key modelReadKey) {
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

func TestModelCache_ACallThatLeavesDoesNotStopTheRead(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize, rememberFor(0))
	reader := &testModelReader{started: make(chan context.Context, 1), release: make(chan struct{}), value: "aliases"}
	type traceKey struct{}

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), traceKey{}, "trace"))
	leaving := lookupAsync(ctx, cache, testReadKey, reader.read)
	readCtx := <-reader.started
	cancel()
	got := <-leaving
	assert.ErrorIs(t, got.err, context.Canceled)
	assert.False(t, got.hit)
	assert.True(t, got.started)

	// The read keeps the call's values, not its cancellation, and has its own timeout.
	require.NoError(t, readCtx.Err())
	assert.Equal(t, "trace", readCtx.Value(traceKey{}))
	deadline, ok := readCtx.Deadline()
	require.True(t, ok)
	assert.WithinDuration(t, time.Now().Add(modelReadTimeout), deadline, 5*time.Second)

	close(reader.release)
	waitForNoRead(t, cache, testReadKey)

	value, hit, _, err := cache.lookup(context.Background(), testReadKey, reader.read)
	require.NoError(t, err)
	assert.True(t, hit, "the read's model is kept after its caller left")
	assert.Equal(t, "aliases", value)
	assert.Equal(t, int32(1), reader.calls.Load())
}

func TestModelCache_TheReadTimesOut(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		cache := newModelCache[string](modelCacheSize, rememberFor(0))
		reader := &testModelReader{release: make(chan struct{})} // never released
		start := time.Now()

		_, _, _, err := cache.lookup(context.Background(), testReadKey, reader.read)

		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, modelReadTimeout, time.Since(start))
	})
}

func TestModelCache_OneReadPerKeyWhileCallsGiveUp(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize, rememberFor(0))
	reader := &testModelReader{started: make(chan context.Context, 1), release: make(chan struct{}), value: "aliases"}

	for i := range 5 {
		ctx, cancel := context.WithCancel(context.Background())
		leaving := lookupAsync(ctx, cache, testReadKey, reader.read)
		if i == 0 {
			<-reader.started
		}
		cancel()
		assert.ErrorIs(t, (<-leaving).err, context.Canceled)
	}

	joined := lookupAsync(context.Background(), cache, testReadKey, reader.read)
	close(reader.release)
	got := <-joined
	require.NoError(t, got.err)
	assert.Equal(t, "aliases", got.value)
	assert.Equal(t, int32(1), reader.calls.Load())
}

func TestModelCache_CallsWithAnotherAuthorizationReadOnTheirOwn(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize, rememberFor(0))
	badKey := modelReadKey{modelCacheKey: testModelKey, authorization: "Bearer bad"}
	goodKey := modelReadKey{modelCacheKey: testModelKey, authorization: "Bearer good"}
	bad := &testModelReader{started: make(chan context.Context, 1), release: make(chan struct{}), value: "late"}
	good := &testModelReader{value: "aliases"}

	held := lookupAsync(context.Background(), cache, badKey, bad.read)
	<-bad.started
	value, hit, _, err := cache.lookup(context.Background(), goodKey, good.read)
	require.NoError(t, err)
	assert.False(t, hit)
	assert.Equal(t, "aliases", value)

	// The held read succeeds too. The model is kept once, by store and model.
	close(bad.release)
	got := <-held
	require.NoError(t, got.err)
	assert.Equal(t, "late", got.value)
	waitForNoRead(t, cache, badKey)
	assert.Equal(t, 1, cache.order.Len())

	value, hit, _, err = cache.lookup(context.Background(), modelReadKey{modelCacheKey: testModelKey}, (&testModelReader{}).read)
	require.NoError(t, err)
	assert.True(t, hit, "a model is the same whoever read it")
	assert.Equal(t, "aliases", value)
	assert.Equal(t, int32(1), bad.calls.Load())
	assert.Equal(t, int32(1), good.calls.Load())
}

func TestModelCache_DoesNotReadForACancelledContext(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize, rememberFor(0))
	reader := &testModelReader{value: "aliases"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, hit, started, err := cache.lookup(ctx, testReadKey, reader.read)
	assert.ErrorIs(t, err, context.Canceled)
	assert.False(t, hit)
	assert.False(t, started)
	assert.Equal(t, int32(0), reader.calls.Load())
}

func TestModelCache_CachedValueIgnoresCancelledContext(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize, rememberFor(0))
	reader := &testModelReader{value: "aliases"}
	_, _, _, err := cache.lookup(context.Background(), testReadKey, reader.read)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	value, hit, _, err := cache.lookup(ctx, testReadKey, reader.read)
	require.NoError(t, err)
	assert.True(t, hit)
	assert.Equal(t, "aliases", value)
}

func TestModelCache_ReadPanicIsAnError(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](modelCacheSize, rememberFor(0))
	panicking := func(context.Context) (string, error) { panic("bad model") }

	_, hit, _, err := cache.lookup(context.Background(), testReadKey, panicking)
	require.ErrorAs(t, err, &FgaMergeEquivalentChecksError{})
	assert.Contains(t, err.Error(), "bad model")
	assert.False(t, hit)

	reader := &testModelReader{value: "aliases"}
	value, hit, _, err := cache.lookup(context.Background(), testReadKey, reader.read)
	require.NoError(t, err)
	assert.False(t, hit)
	assert.Equal(t, "aliases", value)
}

func TestModelCache_EvictsLeastRecentlyUsed(t *testing.T) {
	t.Parallel()

	cache := newModelCache[string](2, rememberFor(0))
	reads := map[string]int{}
	var mu sync.Mutex
	lookup := func(modelId string) bool {
		t.Helper()
		key := modelReadKey{modelCacheKey: modelCacheKey{storeId: testModelKey.storeId, authorizationModelId: modelId}}
		value, hit, _, err := cache.lookup(context.Background(), key, func(context.Context) (string, error) {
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

	cache := newModelCache[string](modelCacheSize, rememberFor(0))
	reader := &testModelReader{value: "aliases"}
	keyFor := func(modelId string) modelReadKey {
		return modelReadKey{modelCacheKey: modelCacheKey{storeId: testModelKey.storeId, authorizationModelId: modelId}}
	}
	for i := range 33 {
		_, _, _, err := cache.lookup(context.Background(), keyFor(string(rune('A'+i))), reader.read)
		require.NoError(t, err)
	}

	assert.Equal(t, 32, cache.order.Len())
	_, hit, _, err := cache.lookup(context.Background(), keyFor("A"), reader.read)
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
	cache := newModelCache[string](modelCacheSize, rememberFor(0))
	keys := []modelReadKey{
		{modelCacheKey: modelCacheKey{storeId: storeA, authorizationModelId: modelA}},
		{modelCacheKey: modelCacheKey{storeId: storeB, authorizationModelId: modelA}}, // two stores, same model ID
		{modelCacheKey: modelCacheKey{storeId: storeA, authorizationModelId: modelB}}, // same store, two models
	}

	for _, key := range keys {
		value, hit, _, err := cache.lookup(context.Background(), key, func(context.Context) (string, error) {
			return key.storeId + "/" + key.authorizationModelId, nil
		})
		require.NoError(t, err)
		assert.False(t, hit, "%v", key)
		assert.Equal(t, key.storeId+"/"+key.authorizationModelId, value)
	}
	for _, key := range keys {
		value, hit, _, err := cache.lookup(context.Background(), key, func(context.Context) (string, error) {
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
		value, hit, started, err := cache.lookup(context.Background(), testReadKey, reader.read)
		require.NoError(t, err)
		assert.False(t, hit)
		assert.True(t, started)
		assert.Equal(t, "aliases", value)
	}
	assert.Equal(t, int32(2), reader.calls.Load())
}
