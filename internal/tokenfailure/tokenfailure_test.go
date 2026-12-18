package tokenfailure

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMarker(t *testing.T) {
	t.Parallel()

	ctx, marker := WithMarker(context.Background())
	assert.False(t, marker.Marked())

	type childKey struct{}
	Mark(context.WithValue(ctx, childKey{}, "child"))
	assert.True(t, marker.Marked(), "a request made with a derived context marks it")
}

func TestMark_OnlyMarksItsOwnMarker(t *testing.T) {
	t.Parallel()

	_, first := WithMarker(context.Background())
	second, secondMarker := WithMarker(context.Background())

	Mark(second)
	Mark(context.Background()) // no marker: nothing to record

	assert.False(t, first.Marked())
	assert.True(t, secondMarker.Marked())
}

func TestMark_IsSafeForConcurrentUse(t *testing.T) {
	t.Parallel()

	ctx, marker := WithMarker(context.Background())
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			Mark(ctx)
			_ = marker.Marked()
		}()
	}
	wg.Wait()

	assert.True(t, marker.Marked())
}

func TestClear(t *testing.T) {
	t.Parallel()

	ctx, marker := WithMarker(context.Background())
	Mark(ctx)
	Clear(ctx)
	assert.False(t, marker.Marked(), "getting a token clears an earlier failure")

	Mark(ctx)
	assert.True(t, marker.Marked(), "a later failure marks it again")

	Clear(context.Background()) // no marker: nothing to clear
	assert.True(t, marker.Marked())
}
