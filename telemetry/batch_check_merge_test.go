package telemetry

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

type recordedAdd struct {
	ctx   context.Context
	value int64
	attrs attribute.Set
}

// recordingCounter keeps every Add, so tests can check values and attributes.
type recordingCounter struct {
	noop.Int64Counter
	mu   sync.Mutex
	adds []recordedAdd
}

func (c *recordingCounter) Add(ctx context.Context, value int64, opts ...metric.AddOption) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.adds = append(c.adds, recordedAdd{ctx: ctx, value: value, attrs: metric.NewAddConfig(opts).Attributes()})
}

type recordingMeter struct {
	noop.Meter
	mu       sync.Mutex
	counters map[string]*recordingCounter
}

func (m *recordingMeter) Int64Counter(name string, _ ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counters == nil {
		m.counters = make(map[string]*recordingCounter)
	}
	if _, ok := m.counters[name]; !ok {
		m.counters[name] = &recordingCounter{}
	}
	return m.counters[name], nil
}

func newRecordingMetrics(configuration *MetricsConfiguration) (*Metrics, *recordingMeter) {
	meter := &recordingMeter{}
	return &Metrics{
		Meter:         meter,
		Counters:      make(map[string]metric.Int64Counter),
		Histograms:    make(map[string]metric.Float64Histogram),
		Configuration: configuration,
	}, meter
}

func TestBatchCheckMergeCounters(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		counter     *Counter
		name        string
		description string
	}{
		{
			counter:     BatchCheckChecksRequested,
			name:        "fga-client.batch_check.checks_requested",
			description: "The total number of checks passed to BatchCheck with MergeEquivalentChecks on, in calls that go on to send them. A call that fails before sending, for example because the model doesn't exist, isn't counted.",
		},
		{
			counter:     BatchCheckChecksSent,
			name:        "fga-client.batch_check.checks_sent",
			description: "The total number of checks sent by BatchCheck with MergeEquivalentChecks on, counted for each request whose last attempt got an HTTP response from the FGA API, with results or an error. A request whose last attempt got no response, like one that failed with a network error, isn't counted.",
		},
		{
			counter:     BatchCheckMergeFallback,
			name:        "fga-client.batch_check.merge_fallback",
			description: BatchCheckMergeFallback.Description,
		},
		{
			counter:     ModelCacheLookup,
			name:        "fga-client.model_cache.lookup",
			description: "The total number of authorization model cache lookups by BatchCheck with MergeEquivalentChecks on.",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			require.NotNil(t, tc.counter)
			assert.Equal(t, tc.name, tc.counter.GetName())
			assert.Equal(t, tc.description, tc.counter.GetDescription())
			assert.NotEmpty(t, tc.counter.GetDescription())
		})
	}
	assert.Equal(t, "fga-client.model_cache.result", FGAClientModelCacheResult.Name)
}

func TestDefaultTelemetryConfiguration_BatchCheckMerge(t *testing.T) {
	t.Parallel()

	config := DefaultTelemetryConfiguration().Metrics

	for name, metricConfig := range map[string]*MetricConfiguration{
		"checks_requested": config.METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED,
		"checks_sent":      config.METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT,
		"merge_fallback":   config.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK,
		"lookup":           config.METRIC_COUNTER_MODEL_CACHE_LOOKUP,
	} {
		require.NotNil(t, metricConfig, name)
		assert.True(t, metricConfig.ATTR_FGA_CLIENT_REQUEST_STORE_ID.Enabled, name)
		assert.True(t, metricConfig.ATTR_FGA_CLIENT_REQUEST_MODEL_ID.Enabled, name)
		// No users, objects or other request details on these metrics.
		assert.Nil(t, metricConfig.ATTR_FGA_CLIENT_USER, name)
		assert.Nil(t, metricConfig.ATTR_URL_FULL, name)
	}

	assert.True(t, config.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK.ATTR_HTTP_RESPONSE_STATUS_CODE.Enabled)
	assert.True(t, config.METRIC_COUNTER_MODEL_CACHE_LOOKUP.ATTR_FGA_CLIENT_MODEL_CACHE_RESULT.Enabled)

	// The cache result only goes on the lookup counter.
	assert.Nil(t, config.METRIC_COUNTER_REQUEST_COUNT.ATTR_FGA_CLIENT_MODEL_CACHE_RESULT)
	assert.Nil(t, config.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK.ATTR_FGA_CLIENT_MODEL_CACHE_RESULT)
}

func TestBatchCheckMergeMetrics_RecordValuesAndAttributes(t *testing.T) {
	t.Parallel()

	ids := map[*Attribute]string{
		FGAClientRequestStoreID: "01GXSB9YR785C4FYS3C0RTG7B2",
		FGAClientRequestModelID: "01GXSA8YR785C4FYS3C0RTG7B1",
	}
	with := func(extra map[*Attribute]string) map[*Attribute]string {
		attrs := map[*Attribute]string{}
		for k, v := range ids {
			attrs[k] = v
		}
		for k, v := range extra {
			attrs[k] = v
		}
		return attrs
	}

	testCases := []struct {
		name          string
		record        func(m *Metrics, attrs map[*Attribute]string) (metric.Int64Counter, error)
		value         int64
		attrs         map[*Attribute]string
		expectedAttrs []attribute.KeyValue
	}{
		{
			name: METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED,
			record: func(m *Metrics, a map[*Attribute]string) (metric.Int64Counter, error) {
				return m.BatchCheckChecksRequested(context.Background(), 7, a)
			},
			value: 7,
			// The cache result isn't enabled for this counter, so it's dropped.
			attrs: with(map[*Attribute]string{FGAClientModelCacheResult: "hit"}),
			expectedAttrs: []attribute.KeyValue{
				attribute.String(ATTR_FGA_CLIENT_REQUEST_STORE_ID, "01GXSB9YR785C4FYS3C0RTG7B2"),
				attribute.String(ATTR_FGA_CLIENT_REQUEST_MODEL_ID, "01GXSA8YR785C4FYS3C0RTG7B1"),
			},
		},
		{
			name: METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT,
			record: func(m *Metrics, a map[*Attribute]string) (metric.Int64Counter, error) {
				return m.BatchCheckChecksSent(context.Background(), 3, a)
			},
			value: 3,
			attrs: with(nil),
			expectedAttrs: []attribute.KeyValue{
				attribute.String(ATTR_FGA_CLIENT_REQUEST_STORE_ID, "01GXSB9YR785C4FYS3C0RTG7B2"),
				attribute.String(ATTR_FGA_CLIENT_REQUEST_MODEL_ID, "01GXSA8YR785C4FYS3C0RTG7B1"),
			},
		},
		{
			name: METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK,
			record: func(m *Metrics, a map[*Attribute]string) (metric.Int64Counter, error) {
				return m.BatchCheckMergeFallback(context.Background(), 1, a)
			},
			value: 1,
			attrs: with(map[*Attribute]string{HTTPResponseStatusCode: "429"}),
			expectedAttrs: []attribute.KeyValue{
				attribute.String(ATTR_FGA_CLIENT_REQUEST_STORE_ID, "01GXSB9YR785C4FYS3C0RTG7B2"),
				attribute.String(ATTR_FGA_CLIENT_REQUEST_MODEL_ID, "01GXSA8YR785C4FYS3C0RTG7B1"),
				attribute.String(ATTR_HTTP_RESPONSE_STATUS_CODE, "429"),
			},
		},
		{
			name: METRIC_COUNTER_MODEL_CACHE_LOOKUP,
			record: func(m *Metrics, a map[*Attribute]string) (metric.Int64Counter, error) {
				return m.ModelCacheLookup(context.Background(), 1, a)
			},
			value: 1,
			attrs: with(map[*Attribute]string{FGAClientModelCacheResult: "miss"}),
			expectedAttrs: []attribute.KeyValue{
				attribute.String(ATTR_FGA_CLIENT_REQUEST_STORE_ID, "01GXSB9YR785C4FYS3C0RTG7B2"),
				attribute.String(ATTR_FGA_CLIENT_REQUEST_MODEL_ID, "01GXSA8YR785C4FYS3C0RTG7B1"),
				attribute.String(ATTR_FGA_CLIENT_MODEL_CACHE_RESULT, "miss"),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			metrics, meter := newRecordingMetrics(DefaultTelemetryConfiguration().Metrics)

			counter, err := tc.record(metrics, tc.attrs)
			require.NoError(t, err)
			require.NotNil(t, counter)

			recorded := meter.counters[tc.name]
			require.NotNil(t, recorded)
			require.Len(t, recorded.adds, 1)
			assert.Equal(t, tc.value, recorded.adds[0].value)
			expected := attribute.NewSet(tc.expectedAttrs...)
			assert.True(t, expected.Equals(&recorded.adds[0].attrs), "attributes = %v; want %v", recorded.adds[0].attrs.ToSlice(), expected.ToSlice())
		})
	}
}

func TestBatchCheckMergeMetrics_Disabled(t *testing.T) {
	t.Parallel()

	record := map[string]func(m *Metrics) (metric.Int64Counter, error){
		METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED: func(m *Metrics) (metric.Int64Counter, error) {
			return m.BatchCheckChecksRequested(context.Background(), 1, map[*Attribute]string{})
		},
		METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT: func(m *Metrics) (metric.Int64Counter, error) {
			return m.BatchCheckChecksSent(context.Background(), 1, map[*Attribute]string{})
		},
		METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK: func(m *Metrics) (metric.Int64Counter, error) {
			return m.BatchCheckMergeFallback(context.Background(), 1, map[*Attribute]string{})
		},
		METRIC_COUNTER_MODEL_CACHE_LOOKUP: func(m *Metrics) (metric.Int64Counter, error) {
			return m.ModelCacheLookup(context.Background(), 1, map[*Attribute]string{})
		},
	}

	for name, recordFn := range record {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// A configuration without the metric leaves it off, like the other metrics.
			metrics, meter := newRecordingMetrics(&MetricsConfiguration{})
			counter, err := recordFn(metrics)
			require.NoError(t, err)
			assert.Nil(t, counter)
			assert.Empty(t, meter.counters)
		})
	}
}

func TestBatchCheckMergeMetrics_NilConfiguration(t *testing.T) {
	t.Parallel()

	metrics, meter := newRecordingMetrics(nil)

	_, err := metrics.ModelCacheLookup(context.Background(), 1, map[*Attribute]string{FGAClientModelCacheResult: "hit"})
	require.NoError(t, err)

	recorded := meter.counters[METRIC_COUNTER_MODEL_CACHE_LOOKUP]
	require.NotNil(t, recorded)
	require.Len(t, recorded.adds, 1)
	assert.Equal(t, 0, recorded.adds[0].attrs.Len())
}

func TestBatchCheckMergeMetrics_RecordWithTheCallersContext(t *testing.T) {
	t.Parallel()

	type key struct{}
	ctx := context.WithValue(context.Background(), key{}, "call")
	record := map[string]func(m *Metrics) (metric.Int64Counter, error){
		METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED: func(m *Metrics) (metric.Int64Counter, error) {
			return m.BatchCheckChecksRequested(ctx, 1, map[*Attribute]string{})
		},
		METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT: func(m *Metrics) (metric.Int64Counter, error) {
			return m.BatchCheckChecksSent(ctx, 1, map[*Attribute]string{})
		},
		METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK: func(m *Metrics) (metric.Int64Counter, error) {
			return m.BatchCheckMergeFallback(ctx, 1, map[*Attribute]string{})
		},
		METRIC_COUNTER_MODEL_CACHE_LOOKUP: func(m *Metrics) (metric.Int64Counter, error) {
			return m.ModelCacheLookup(ctx, 1, map[*Attribute]string{})
		},
	}

	for name, recordFn := range record {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			metrics, meter := newRecordingMetrics(DefaultTelemetryConfiguration().Metrics)
			_, err := recordFn(metrics)
			require.NoError(t, err)

			require.Len(t, meter.counters[name].adds, 1)
			assert.Equal(t, "call", meter.counters[name].adds[0].ctx.Value(key{}))
		})
	}
}
