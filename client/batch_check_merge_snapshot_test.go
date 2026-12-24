package client

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fgaSdk "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/telemetry"
)

// changingContext encodes as "first" the first two times, then as "later": a MarshalJSON
// whose output changes from call to call.
type changingContext struct{ calls *atomic.Int32 }

func (c changingContext) MarshalJSON() ([]byte, error) {
	if c.calls.Add(1) <= 2 {
		return []byte(`"first"`), nil
	}
	return []byte(`"later"`), nil
}

// The SDK encodes each context once, then groups and sends that copy. So a MarshalJSON whose
// output changes runs once per context, and what's sent is what was compared.
func TestBatchCheckMerge_EncodesEachContextOnce(t *testing.T) {
	t.Run("context", func(t *testing.T) {
		server := newFakeFgaServer(t)
		client := newMergeTestClient(t, server.server.URL)
		var calls atomic.Int32
		checks := mergeTestChecks()[:2]
		for i := range checks {
			checks[i].Context = &map[string]interface{}{"value": changingContext{&calls}}
		}

		response, err := mergedBatchCheck(client, checks, BatchCheckOptions{})

		require.NoError(t, err)
		assert.Len(t, response.GetResult(), 2)
		assert.Equal(t, int32(2), calls.Load())
		bodies := server.sentBodies(t)
		require.Len(t, bodies, 1)
		require.Len(t, bodies[0].Checks, 1)
		assert.Equal(t, "merged-1", bodies[0].Checks[0].CorrelationId)
		assert.Equal(t, &map[string]interface{}{"value": "first"}, bodies[0].Checks[0].Context)
	})

	t.Run("condition context", func(t *testing.T) {
		server := newFakeFgaServer(t)
		client := newMergeTestClient(t, server.server.URL)
		var calls atomic.Int32
		checks := mergeTestChecks()[:2]
		for i := range checks {
			checks[i].ContextualTuples = []ClientContextualTupleKey{{
				User: "user:anne", Relation: "viewer", Object: "document:2",
				Condition: &fgaSdk.RelationshipCondition{Name: "in_region", Context: &map[string]interface{}{"value": changingContext{&calls}}},
			}}
		}

		_, err := mergedBatchCheck(client, checks, BatchCheckOptions{})

		require.NoError(t, err)
		assert.Equal(t, int32(2), calls.Load())
		bodies := server.sentBodies(t)
		require.Len(t, bodies, 1)
		require.Len(t, bodies[0].Checks, 1)
		tuples := bodies[0].Checks[0].ContextualTuples.TupleKeys
		require.Len(t, tuples, 1)
		assert.Equal(t, &map[string]interface{}{"value": "first"}, tuples[0].Condition.Context)
	})
}

// With nothing to merge, the option on sends the same bytes as the option off: numbers keep
// their text, a pointer to a nil map is still sent as null, and no context stays absent.
func TestBatchCheckMerge_SendsContextsAsTheOptionOffDoes(t *testing.T) {
	bigInt, ok := new(big.Int).SetString("123456789012345678901234567890", 10)
	require.True(t, ok)
	values := map[string]interface{}{
		"json.Number":      json.Number("123456789012345678901234567890"),
		"big.Int":          bigInt,
		"max uint64":       uint64(math.MaxUint64),
		"float 1e21":       1e21,
		"json.Number 1e21": json.Number("1e21"),
		"json.Number 1.0":  json.Number("1.0"),
		"float 0.1":        0.1,
		"html":             "<a&b>",
		"nested":           []interface{}{map[string]interface{}{"n": json.Number("-0")}},
		"empty map":        map[string]interface{}{},
		"nil":              nil,
	}
	withCondition := func(context *map[string]interface{}) []ClientContextualTupleKey {
		return []ClientContextualTupleKey{{
			User: "user:anne", Relation: "viewer", Object: "document:2",
			Condition: &fgaSdk.RelationshipCondition{Name: "in_region", Context: context},
		}}
	}
	checks := []ClientBatchCheckItem{
		{User: "user:anne", Relation: "viewer", Object: "document:1", CorrelationId: "a", Context: &values},
		{User: "user:bob", Relation: "viewer", Object: "document:1", CorrelationId: "b", Context: new(map[string]interface{})},
		{User: "user:carl", Relation: "viewer", Object: "document:1", CorrelationId: "c"},
		{User: "user:dana", Relation: "viewer", Object: "document:1", CorrelationId: "d", ContextualTuples: withCondition(&values)},
		{User: "user:erin", Relation: "viewer", Object: "document:1", CorrelationId: "e", ContextualTuples: withCondition(new(map[string]interface{}))},
		{User: "user:finn", Relation: "viewer", Object: "document:1", CorrelationId: "f", ContextualTuples: withCondition(nil)},
	}
	send := func(merge bool) string {
		server := newFakeFgaServer(t)
		client := newMergeTestClient(t, server.server.URL)
		_, err := client.BatchCheck(t.Context()).
			Body(ClientBatchCheckRequest{Checks: checks}).
			Options(BatchCheckOptions{MergeEquivalentChecks: fgaSdk.ToPtr(merge)}).
			Execute()
		require.NoError(t, err)
		server.mu.Lock()
		defer server.mu.Unlock()
		require.Len(t, server.batchRequests, 1)
		return string(server.batchRequests[0].body)
	}

	on := send(true)

	assert.Equal(t, send(false), on)
	for _, text := range []string{
		`123456789012345678901234567890`, `18446744073709551615`, `1e+21`, `1e21`, `1.0`, `0.1`, `-0`,
		`\u003ca\u0026b\u003e`, `"context":null`,
	} {
		assert.Contains(t, on, text)
	}

	// Invalid UTF-8 is sent as U+FFFD. Go 1.26 escapes it with the option off but not in the
	// copy, so it's checked as a value.
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)
	_, err := mergedBatchCheck(client, []ClientBatchCheckItem{
		{User: "user:anne", Relation: "viewer", Object: "document:1", CorrelationId: "a", Context: &map[string]interface{}{"value": "\xff"}},
	}, BatchCheckOptions{})
	require.NoError(t, err)
	assert.Equal(t, &map[string]interface{}{"value": "\uFFFD"}, server.sentBodies(t)[0].Checks[0].Context)
}

type failingMarshaler struct{}

var errFailingMarshaler = errors.New("can't encode")

func (failingMarshaler) MarshalJSON() ([]byte, error) { return nil, errFailingMarshaler }

// A context json.Marshal can't encode fails the call before the model read or any check is
// sent. The error is json.Marshal's own, which the option off's error also wraps.
func TestBatchCheckMerge_FailsBeforeSendingWhenAContextCantBeEncoded(t *testing.T) {
	deep := map[string]interface{}{}
	inner := deep
	for range 10_001 {
		next := map[string]interface{}{}
		inner["value"] = next
		inner = next
	}
	testCases := []struct {
		name      string
		value     interface{}
		condition bool
		check     func(t *testing.T, err error)
	}{
		{name: "NaN", value: math.NaN(), check: func(t *testing.T, err error) {
			var unsupported *json.UnsupportedValueError
			require.ErrorAs(t, err, &unsupported)
		}},
		{name: "channel in a condition context", value: make(chan int), condition: true, check: func(t *testing.T, err error) {
			var unsupported *json.UnsupportedTypeError
			require.ErrorAs(t, err, &unsupported)
		}},
		{name: "MarshalJSON error", value: failingMarshaler{}, check: func(t *testing.T, err error) {
			require.ErrorIs(t, err, errFailingMarshaler)
		}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			checks := mergeTestChecks()
			context := &map[string]interface{}{"value": tc.value}
			if tc.condition {
				checks[1].ContextualTuples = []ClientContextualTupleKey{{
					User: "user:anne", Relation: "viewer", Object: "document:2",
					Condition: &fgaSdk.RelationshipCondition{Name: "in_region", Context: context},
				}}
			} else {
				checks[1].Context = context
			}
			for _, merge := range []bool{true, false} {
				server := newFakeFgaServer(t)
				client := newMergeTestClient(t, server.server.URL)
				meter := recordMetrics(t, client)

				_, err := client.BatchCheck(t.Context()).
					Body(ClientBatchCheckRequest{Checks: checks}).
					Options(BatchCheckOptions{MergeEquivalentChecks: fgaSdk.ToPtr(merge)}).
					Execute()

				tc.check(t, err)
				assert.Equal(t, 0, server.modelReadCount())
				assert.Equal(t, 0, server.batchRequestCount())
				assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED))
			}
		})
	}

	// Past 10,000 levels, Go 1.27's encoder fails, and Go 1.26's output can't be decoded.
	t.Run("nested over 10,000 levels", func(t *testing.T) {
		server := newFakeFgaServer(t)
		client := newMergeTestClient(t, server.server.URL)
		checks := mergeTestChecks()
		checks[1].Context = &deep

		_, err := mergedBatchCheck(client, checks, BatchCheckOptions{})

		require.ErrorContains(t, err, "exceeded max depth")
		assert.Equal(t, 0, server.modelReadCount())
		assert.Equal(t, 0, server.batchRequestCount())
	})
}

func TestSnapshotChecks(t *testing.T) {
	t.Parallel()

	nilMap := new(map[string]interface{})
	checkContext := map[string]interface{}{"region": "eu", "limit": 10}
	conditionContext := map[string]interface{}{"ip": "10.0.0.1"}
	withCondition := &fgaSdk.RelationshipCondition{Name: "in_region", Context: &conditionContext}
	withoutContext := &fgaSdk.RelationshipCondition{Name: "in_region"}
	checks := []ClientBatchCheckItem{
		{CorrelationId: "a", Context: &checkContext, ContextualTuples: []ClientContextualTupleKey{
			{User: "user:anne", Relation: "viewer", Object: "document:1", Condition: withCondition},
			{User: "user:anne", Relation: "viewer", Object: "document:2"},
			{User: "user:anne", Relation: "viewer", Object: "document:3", Condition: withoutContext},
		}},
		{CorrelationId: "b", Context: nilMap, ContextualTuples: []ClientContextualTupleKey{}},
		{CorrelationId: "c"},
	}

	snapshot, err := snapshotChecks(checks)

	require.NoError(t, err)
	require.Len(t, snapshot, 3)
	assert.NotSame(t, checks[0].Context, snapshot[0].Context)
	assert.Equal(t, &map[string]interface{}{"region": "eu", "limit": json.Number("10")}, snapshot[0].Context)
	tuples := snapshot[0].ContextualTuples
	require.Len(t, tuples, 3)
	assert.NotSame(t, withCondition, tuples[0].Condition)
	assert.Equal(t, &fgaSdk.RelationshipCondition{Name: "in_region", Context: &map[string]interface{}{"ip": "10.0.0.1"}}, tuples[0].Condition)
	assert.Nil(t, tuples[1].Condition)
	assert.Equal(t, withoutContext, tuples[2].Condition)
	assert.NotSame(t, nilMap, snapshot[1].Context)
	require.NotNil(t, snapshot[1].Context, "a pointer to a nil map stays one")
	assert.Nil(t, *snapshot[1].Context)
	assert.NotNil(t, snapshot[1].ContextualTuples, "an empty list stays apart from none")
	assert.Empty(t, snapshot[1].ContextualTuples)
	assert.Nil(t, snapshot[2].Context)
	assert.Nil(t, snapshot[2].ContextualTuples)

	// The caller's checks keep their own values.
	assert.Same(t, &checkContext, checks[0].Context)
	assert.Same(t, withCondition, checks[0].ContextualTuples[0].Condition)
	assert.Same(t, &conditionContext, withCondition.Context)
	assert.Equal(t, 10, checkContext["limit"])
}
