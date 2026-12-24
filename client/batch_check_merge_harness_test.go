package client

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	fgaSdk "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/credentials"
	"github.com/openfga/go-sdk/telemetry"
)

// The BatchCheck merge tests use httptest servers. Like the rest of this package's tests
// (which swap http.DefaultTransport with httpmock), they don't run in parallel, and each
// client has its own transport.

const (
	mergeStoreId      = "01YCP46JKYM8FJCQ37NMBYHE5X"
	mergeOtherStoreId = "01YCP46JKYM8FJCQ37NMBYHE6Y"
	mergeModelId      = "01GXSA8YR785C4FYS3C0RTG7B1"
	mergeOtherModelId = "01HVMMBCMGZNT3SED4Z17ECXCA"
)

// define viewer: [user], can_view: viewer, can_share: can_view, editor: [user]
const mergeTestModel = `{
	"id": "01GXSA8YR785C4FYS3C0RTG7B1",
	"schema_version": "1.1",
	"type_definitions": [
		{"type": "user"},
		{
			"type": "document",
			"relations": {
				"viewer": {"this": {}},
				"can_view": {"computedUserset": {"relation": "viewer"}},
				"can_share": {"computedUserset": {"relation": "can_view"}},
				"editor": {"this": {}}
			},
			"metadata": {
				"relations": {
					"viewer": {"directly_related_user_types": [{"type": "user"}]},
					"can_view": {"directly_related_user_types": []},
					"can_share": {"directly_related_user_types": []},
					"editor": {"directly_related_user_types": [{"type": "user"}]}
				}
			}
		}
	]
}`

func mergeTestChecks() []ClientBatchCheckItem {
	return []ClientBatchCheckItem{
		{User: "user:anne", Relation: "viewer", Object: "document:1", CorrelationId: "a"},
		{User: "user:anne", Relation: "can_view", Object: "document:1", CorrelationId: "b"},
		{User: "user:anne", Relation: "can_share", Object: "document:1", CorrelationId: "c"},
		{User: "user:anne", Relation: "editor", Object: "document:1", CorrelationId: "d"},
	}
}

// sentCheck is a check as it reached the server: its correlation ID and relation.
type sentCheck struct {
	id       string
	relation string
}

var unmergedSent = []sentCheck{{"a", "viewer"}, {"b", "can_view"}, {"c", "can_share"}, {"d", "editor"}}

type recordedRequest struct {
	path   string
	header http.Header
	body   []byte
}

// fakeFgaServer answers model reads and BatchCheck requests, and records them.
type fakeFgaServer struct {
	server *httptest.Server

	mu sync.Mutex
	// modelStatus and modelBody answer model reads. A status of 0 is 200.
	modelStatus int
	modelBody   string
	// modelRetryAfter, if set, is the Retry-After header of model reads.
	modelRetryAfter string
	// modelGate, if set, holds every model read until it's closed.
	modelGate chan struct{}
	// modelBodyCut, if set, cuts the model read's body short, so reading it fails.
	modelBodyCut bool
	// batchStatus returns the status of the nth BatchCheck request (from 1), or 0 for 200.
	batchStatus func(n int) int
	// answer returns a check's result, or false to leave it out.
	answer func(item fgaSdk.BatchCheckItem) (fgaSdk.BatchCheckSingleResult, bool)
	// extraResults are added to every BatchCheck response.
	extraResults map[string]fgaSdk.BatchCheckSingleResult

	modelReads    []recordedRequest
	batchRequests []recordedRequest
}

func newFakeFgaServer(t *testing.T) *fakeFgaServer {
	t.Helper()
	fake := &fakeFgaServer{
		modelBody: `{"authorization_model": ` + mergeTestModel + `}`,
		answer: func(item fgaSdk.BatchCheckItem) (fgaSdk.BatchCheckSingleResult, bool) {
			return fgaSdk.BatchCheckSingleResult{Allowed: fgaSdk.ToPtr(item.TupleKey.Relation == "viewer")}, true
		},
	}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(fake.server.Close)
	return fake
}

// gateModelReads holds model reads until the returned function is called.
func (f *fakeFgaServer) gateModelReads(t *testing.T) func() {
	gate := make(chan struct{})
	f.mu.Lock()
	f.modelGate = gate
	f.mu.Unlock()
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return release
}

func (f *fakeFgaServer) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	request := recordedRequest{path: r.URL.Path, header: r.Header.Clone(), body: body}
	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/authorization-models/"):
		f.mu.Lock()
		f.modelReads = append(f.modelReads, request)
		gate, status, responseBody, bodyCut, retryAfter := f.modelGate, f.modelStatus, f.modelBody, f.modelBodyCut, f.modelRetryAfter
		f.mu.Unlock()
		if gate != nil {
			<-gate
		}
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		if bodyCut {
			w.Header().Set("Content-Length", strconv.Itoa(len(responseBody)+100))
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		_, _ = w.Write([]byte(responseBody))
		if bodyCut {
			// Sends the status and part of the body, then drops the connection.
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}

	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/batch-check"):
		f.mu.Lock()
		f.batchRequests = append(f.batchRequests, request)
		n := len(f.batchRequests)
		f.mu.Unlock()
		if f.batchStatus != nil {
			if status := f.batchStatus(n); status != 0 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"code":"validation_error","message":"failed"}`))
				return
			}
		}
		var batch fgaSdk.BatchCheckRequest
		_ = json.Unmarshal(body, &batch)
		results := map[string]fgaSdk.BatchCheckSingleResult{}
		for _, item := range batch.Checks {
			if result, ok := f.answer(item); ok {
				results[item.CorrelationId] = result
			}
		}
		for id, result := range f.extraResults {
			results[id] = result
		}
		_ = json.NewEncoder(w).Encode(fgaSdk.BatchCheckResponse{Result: &results})

	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"undefined_endpoint","message":"unexpected request"}`))
	}
}

// requests returns copies of the model reads and BatchCheck requests so far, so tests can
// assert on them without holding the server's lock.
func (f *fakeFgaServer) requests() (modelReads, batchRequests []recordedRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.modelReads), slices.Clone(f.batchRequests)
}

func (f *fakeFgaServer) modelReadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.modelReads)
}

func (f *fakeFgaServer) batchRequestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.batchRequests)
}

func (f *fakeFgaServer) modelIdsRead() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]string, len(f.modelReads))
	for i, read := range f.modelReads {
		ids[i] = read.path[strings.LastIndex(read.path, "/")+1:]
	}
	return ids
}

func (f *fakeFgaServer) sentBodies(t *testing.T) []fgaSdk.BatchCheckRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	bodies := make([]fgaSdk.BatchCheckRequest, len(f.batchRequests))
	for i, request := range f.batchRequests {
		require.NoError(t, json.Unmarshal(request.body, &bodies[i]))
	}
	return bodies
}

func (f *fakeFgaServer) sentChecks(t *testing.T) []sentCheck {
	t.Helper()
	var sent []sentCheck
	for _, body := range f.sentBodies(t) {
		for _, item := range body.Checks {
			sent = append(sent, sentCheck{id: item.CorrelationId, relation: item.TupleKey.Relation})
		}
	}
	return sent
}

type mergeClientOption func(*ClientConfiguration)

func withRetries(maxRetry int) mergeClientOption {
	return func(config *ClientConfiguration) {
		config.RetryParams = &fgaSdk.RetryParams{MaxRetry: maxRetry, MinWaitInMs: 1}
	}
}

func withTokenIssuer(issuerURL string) mergeClientOption {
	return func(config *ClientConfiguration) {
		config.Credentials = &credentials.Credentials{
			Method: credentials.CredentialsMethodClientCredentials,
			Config: &credentials.Config{
				ClientCredentialsClientId:       "client-id",
				ClientCredentialsClientSecret:   "client-secret",
				ClientCredentialsApiTokenIssuer: issuerURL,
			},
		}
	}
}

// withClientTimeout sets the HTTP client's Timeout. The SDK copies it to the client that
// requests tokens.
func withClientTimeout(timeout time.Duration) mergeClientOption {
	return func(config *ClientConfiguration) {
		config.HTTPClient.Timeout = timeout
	}
}

// withDebug turns on the client's Debug, so it logs why checks are sent unmerged.
func withDebug() mergeClientOption {
	return func(config *ClientConfiguration) {
		config.Debug = true
	}
}

func withTransport(transport http.RoundTripper) mergeClientOption {
	return func(config *ClientConfiguration) {
		config.HTTPClient = &http.Client{Transport: transport}
	}
}

func newMergeTestClient(t *testing.T, apiURL string, options ...mergeClientOption) *OpenFgaClient {
	t.Helper()
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	config := &ClientConfiguration{
		ApiUrl:               apiURL,
		StoreId:              mergeStoreId,
		AuthorizationModelId: mergeModelId,
		HTTPClient:           &http.Client{Transport: transport},
		RetryParams:          &fgaSdk.RetryParams{MaxRetry: 0, MinWaitInMs: 1},
	}
	for _, option := range options {
		option(config)
	}
	client, err := NewSdkClient(config)
	require.NoError(t, err)
	return client
}

func mergedBatchCheck(client *OpenFgaClient, checks []ClientBatchCheckItem, options BatchCheckOptions) (*fgaSdk.BatchCheckResponse, error) {
	return mergedBatchCheckContext(context.Background(), client, checks, options)
}

func mergedBatchCheckContext(ctx context.Context, client *OpenFgaClient, checks []ClientBatchCheckItem, options BatchCheckOptions) (*fgaSdk.BatchCheckResponse, error) {
	options.MergeEquivalentChecks = fgaSdk.ToPtr(true)
	return client.BatchCheck(ctx).Body(ClientBatchCheckRequest{Checks: checks}).Options(options).Execute()
}

// allowedByID returns whether each check is allowed, by correlation ID. Every result must
// have an explicit allowed, so an empty result can't pass for a denial.
func allowedByID(t *testing.T, response *fgaSdk.BatchCheckResponse) map[string]bool {
	t.Helper()
	allowed := map[string]bool{}
	for id, result := range response.GetResult() {
		require.NotNil(t, result.Allowed, "result for %s has no allowed", id)
		allowed[id] = *result.Allowed
	}
	return allowed
}

// mergeReadKey is the read key of calls without their own Authorization header.
var mergeReadKey = modelReadKey{modelCacheKey: modelCacheKey{mergeStoreId, mergeModelId}}

// waitFor returns once done reports true, or fails the test after 10 seconds.
func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("waited 10 seconds for %s", what)
		}
		runtime.Gosched()
	}
}

// waitForModelRead returns once a read of key is in flight.
func waitForModelRead[V any](t *testing.T, cache *modelCache[V], key modelReadKey) {
	t.Helper()
	waitFor(t, "the model read to start", func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		return cache.reads[key] != nil
	})
}

// logRecorder keeps what the standard logger writes while a test runs.
type logRecorder struct {
	mu     sync.Mutex
	output strings.Builder
}

func (r *logRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.output.Write(p)
}

// all returns everything logged.
func (r *logRecorder) all() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.output.String()
}

// fallbackLogs returns each logged merge fallback: its message as "msg", and its fields by
// name. The error is the last field and can hold spaces.
func (r *logRecorder) fallbackLogs() []map[string]string {
	var logged []map[string]string
	for _, line := range strings.Split(r.all(), "\n") {
		start := strings.Index(line, "merge_equivalent_checks: ")
		if start < 0 {
			continue
		}
		fields := map[string]string{}
		rest, errorField, _ := strings.Cut(line[start:], " error=")
		fields["error"] = errorField
		message, rest, _ := strings.Cut(rest, " store_id=")
		fields["msg"] = message
		for _, field := range strings.Fields("store_id=" + rest) {
			name, value, _ := strings.Cut(field, "=")
			fields[name] = value
		}
		logged = append(logged, fields)
	}
	return logged
}

// recordLogs records the standard logger's output until the test ends. It swaps a global,
// so tests that use it don't run in parallel.
func recordLogs(t *testing.T) *logRecorder {
	t.Helper()
	recorder := &logRecorder{}
	previous := log.Writer()
	log.SetOutput(recorder)
	t.Cleanup(func() { log.SetOutput(previous) })
	return recorder
}

type counterAdd struct {
	value int64
	attrs map[string]string
}

type recordingCounter struct {
	noop.Int64Counter
	mu       sync.Mutex
	adds     []counterAdd
	contexts []context.Context
}

func (c *recordingCounter) Add(ctx context.Context, value int64, options ...metric.AddOption) {
	set := metric.NewAddConfig(options).Attributes()
	attrs := map[string]string{}
	for _, kv := range set.ToSlice() {
		attrs[string(kv.Key)] = kv.Value.AsString()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.adds = append(c.adds, counterAdd{value: value, attrs: attrs})
	c.contexts = append(c.contexts, ctx)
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
		m.counters = map[string]*recordingCounter{}
	}
	if m.counters[name] == nil {
		m.counters[name] = &recordingCounter{}
	}
	return m.counters[name], nil
}

func (m *recordingMeter) adds(name string) []counterAdd {
	m.mu.Lock()
	counter := m.counters[name]
	m.mu.Unlock()
	if counter == nil {
		return nil
	}
	counter.mu.Lock()
	defer counter.mu.Unlock()
	return append([]counterAdd(nil), counter.adds...)
}

// contexts returns the context of each measurement of a counter.
func (m *recordingMeter) contexts(name string) []context.Context {
	m.mu.Lock()
	counter := m.counters[name]
	m.mu.Unlock()
	if counter == nil {
		return nil
	}
	counter.mu.Lock()
	defer counter.mu.Unlock()
	return append([]context.Context(nil), counter.contexts...)
}

// recordMetrics sends the client's metrics to a recording meter.
func recordMetrics(t *testing.T, client *OpenFgaClient) *recordingMeter {
	t.Helper()
	metrics, ok := telemetry.Get(telemetry.TelemetryFactoryParameters{Configuration: client.GetConfig().Telemetry}).Metrics.(*telemetry.Metrics)
	require.True(t, ok)
	meter := &recordingMeter{}
	metrics.Meter = meter
	return meter
}

var mergeTestAttributes = map[string]string{
	telemetry.ATTR_FGA_CLIENT_REQUEST_STORE_ID: mergeStoreId,
	telemetry.ATTR_FGA_CLIENT_REQUEST_MODEL_ID: mergeModelId,
}

func withAttributes(extra map[string]string) map[string]string {
	attrs := map[string]string{}
	for k, v := range mergeTestAttributes {
		attrs[k] = v
	}
	for k, v := range extra {
		attrs[k] = v
	}
	return attrs
}
