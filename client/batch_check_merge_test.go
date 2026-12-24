package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openfga/language/pkg/go/utils/equivalentchecks"

	fgaSdk "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/oauth2"
	"github.com/openfga/go-sdk/telemetry"
)

func TestBatchCheckMerge_MergesAliasesAndCopiesTheAnswerBack(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)
	checks := mergeTestChecks()

	response, err := mergedBatchCheck(client, checks, BatchCheckOptions{})

	require.NoError(t, err)
	assert.Equal(t, 1, server.modelReadCount())
	assert.Equal(t, []sentCheck{{"merged-1", "viewer"}, {"d", "editor"}}, server.sentChecks(t))
	assert.Equal(t, mergeModelId, server.sentBodies(t)[0].GetAuthorizationModelId())
	assert.Equal(t, map[string]bool{"a": true, "b": true, "c": true, "d": false}, allowedByID(t, response))
	for id, result := range response.GetResult() {
		assert.Nil(t, result.Error, id)
	}
	assert.Equal(t, mergeTestChecks(), checks, "the caller's checks don't change")
}

func TestBatchCheckMerge_MergesChecksThatWouldLandInDifferentBatches(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)

	response, err := mergedBatchCheck(client, mergeTestChecks()[:3], BatchCheckOptions{MaxBatchSize: fgaSdk.ToPtr(int32(1))})

	require.NoError(t, err)
	assert.Equal(t, []sentCheck{{"merged-1", "viewer"}}, server.sentChecks(t))
	assert.Len(t, response.GetResult(), 3)
}

func TestBatchCheckMerge_ChunksTheChecksToSend(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)
	checks := mergeTestChecks()
	checks = append(checks, ClientBatchCheckItem{User: "user:bob", Relation: "can_share", Object: "document:1", CorrelationId: "e"})

	response, err := mergedBatchCheck(client, checks, BatchCheckOptions{MaxBatchSize: fgaSdk.ToPtr(int32(2)), MaxParallelRequests: fgaSdk.ToPtr(int32(1))})

	require.NoError(t, err)
	bodies := server.sentBodies(t)
	require.Len(t, bodies, 2)
	assert.Len(t, bodies[0].Checks, 2)
	assert.Len(t, bodies[1].Checks, 1)
	assert.ElementsMatch(t, []sentCheck{{"merged-1", "viewer"}, {"d", "editor"}, {"e", "viewer"}}, server.sentChecks(t))
	assert.Len(t, response.GetResult(), 5)
}

func TestBatchCheckMerge_ReadsTheModelOnceForParallelAndLaterCalls(t *testing.T) {
	const calls = 50
	server := newFakeFgaServer(t)
	release := server.gateModelReads(t)
	client := newMergeTestClient(t, server.server.URL)

	var wg sync.WaitGroup
	responses := make([]*fgaSdk.BatchCheckResponse, calls)
	errs := make([]error, calls)
	for i := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			responses[i], errs[i] = mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
		}()
	}
	// Calls that start before the read returns wait for it, and later ones use its model.
	waitFor(t, "the model read to reach the server", func() bool { return server.modelReadCount() == 1 })
	release()
	wg.Wait()

	for i := range calls {
		require.NoError(t, errs[i])
		assert.Equal(t, map[string]bool{"a": true, "b": true, "c": true, "d": false}, allowedByID(t, responses[i]))
	}
	assert.Equal(t, 1, server.modelReadCount())
	assert.Equal(t, calls, server.batchRequestCount())

	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, server.modelReadCount())
}

func TestBatchCheckMerge_CopiesOfTheClientShareTheCache(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)

	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	require.NoError(t, err)

	// ReadLatestAuthorizationModel keeps a copy of the client.
	request := client.ReadLatestAuthorizationModel(context.Background()).(*SdkClientReadLatestAuthorizationModelRequest)
	clientCopy := request.Client
	_, err = mergedBatchCheck(&clientCopy, mergeTestChecks(), BatchCheckOptions{})
	require.NoError(t, err)

	assert.Same(t, client.modelCache, clientCopy.modelCache)
	assert.Equal(t, 1, server.modelReadCount())
}

func TestBatchCheckMerge_WorksWithoutACache(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)
	client.modelCache = nil

	for range 2 {
		response, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
		require.NoError(t, err)
		assert.Len(t, response.GetResult(), 4)
	}
	assert.Equal(t, 2, server.modelReadCount())
}

func TestBatchCheckMerge_RequiresAModelId(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL, func(config *ClientConfiguration) {
		config.AuthorizationModelId = ""
	})

	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})

	var required FgaRequiredParamError
	require.ErrorAs(t, err, &required)
	assert.Equal(t, "AuthorizationModelId", required.Param())
	assert.Contains(t, err.Error(), "MergeEquivalentChecks")
	assert.Equal(t, 0, server.modelReadCount())
	assert.Equal(t, 0, server.batchRequestCount())
}

func TestBatchCheckMerge_RequiresAStoreId(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL, func(config *ClientConfiguration) {
		config.StoreId = ""
	})

	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})

	var required FgaRequiredParamError
	require.ErrorAs(t, err, &required)
	assert.Equal(t, "StoreId", required.Param())
	assert.Equal(t, 0, server.modelReadCount())
	assert.Equal(t, 0, server.batchRequestCount())
}

func TestBatchCheckMerge_TheModelIdInTheOptionsWins(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)

	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{AuthorizationModelId: fgaSdk.ToPtr(mergeOtherModelId)})
	require.NoError(t, err)
	_, err = mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	require.NoError(t, err)

	assert.Equal(t, []string{mergeOtherModelId, mergeModelId}, server.modelIdsRead())
	bodies := server.sentBodies(t)
	require.Len(t, bodies, 2)
	assert.Equal(t, mergeOtherModelId, bodies[0].GetAuthorizationModelId())
	assert.Equal(t, mergeModelId, bodies[1].GetAuthorizationModelId())
}

func TestBatchCheckMerge_UsesTheModelIdInTheOptionsWhenNoneIsConfigured(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL, func(config *ClientConfiguration) {
		config.AuthorizationModelId = ""
	})

	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{AuthorizationModelId: fgaSdk.ToPtr(mergeOtherModelId)})

	require.NoError(t, err)
	assert.Equal(t, []string{mergeOtherModelId}, server.modelIdsRead())
	assert.Equal(t, mergeOtherModelId, server.sentBodies(t)[0].GetAuthorizationModelId())
	assert.Len(t, server.sentChecks(t), 2)
}

func TestBatchCheckMerge_UsesTheStoreIdInTheOptionsForTheReadAndTheChecks(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)

	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{StoreId: fgaSdk.ToPtr(mergeOtherStoreId)})

	require.NoError(t, err)
	modelReads, batchRequests := server.requests()
	require.Len(t, modelReads, 1)
	require.Len(t, batchRequests, 1)
	assert.Equal(t, "/stores/"+mergeOtherStoreId+"/authorization-models/"+mergeModelId, modelReads[0].path)
	assert.Equal(t, "/stores/"+mergeOtherStoreId+"/batch-check", batchRequests[0].path)
}

func TestBatchCheckMerge_TheReadKeepsItsOwnCopyOfTheHeaders(t *testing.T) {
	server := newFakeFgaServer(t)
	release := server.gateModelReads(t)
	client := newMergeTestClient(t, server.server.URL)

	// The call starts the read with its headers, then gives up while the read goes on.
	headers := map[string]string{"X-Caller": "first"}
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := mergedBatchCheckContext(ctx, client, mergeTestChecks(), BatchCheckOptions{RequestOptions: RequestOptions{Headers: headers}})
		first <- err
	}()
	waitForModelRead(t, client.modelCache, mergeReadKey)
	cancel()
	require.ErrorIs(t, <-first, context.Canceled)
	// The caller reuses its map once BatchCheck returns. If the read still used the map,
	// -race would report this.
	headers["X-Caller"] = "changed"
	headers["X-Other"] = "added"
	release()
	waitForNoRead(t, client.modelCache, mergeReadKey)

	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	require.NoError(t, err)
	modelReads, _ := server.requests()
	require.Len(t, modelReads, 1)
	assert.Equal(t, "first", modelReads[0].header.Get("X-Caller"))
	assert.Empty(t, modelReads[0].header.Get("X-Other"))
}

// A call whose Authorization header can't read the model doesn't fail a call with another one.
func TestBatchCheckMerge_ACallWithOtherCredentialsDoesNotShareARead(t *testing.T) {
	server := newFakeFgaServer(t)
	badReadArrived := make(chan struct{})
	releaseBadRead := make(chan struct{})
	t.Cleanup(func() { close(releaseBadRead) })
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer bad" {
			server.handle(w, r)
			return
		}
		if strings.Contains(r.URL.Path, "/authorization-models/") {
			close(badReadArrived)
			<-releaseBadRead
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"forbidden","message":"no"}`))
	}))
	t.Cleanup(api.Close)
	client := newMergeTestClient(t, api.URL)

	bad := make(chan error, 1)
	go func() {
		_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{RequestOptions: RequestOptions{
			Headers: map[string]string{"Authorization": "Bearer bad"},
		}})
		bad <- err
	}()
	<-badReadArrived

	response, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{RequestOptions: RequestOptions{
		Headers: map[string]string{"authorization": "Bearer good"},
	}})

	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"a": true, "b": true, "c": true, "d": false}, allowedByID(t, response))
	assert.Equal(t, []sentCheck{{"merged-1", "viewer"}, {"d", "editor"}}, server.sentChecks(t))
	releaseBadRead <- struct{}{}
	var auth fgaSdk.FgaApiAuthenticationError
	require.ErrorAs(t, <-bad, &auth)
	assert.Equal(t, http.StatusForbidden, auth.ResponseStatusCode())
	modelReads, batchRequests := server.requests()
	require.Len(t, modelReads, 1, "the good call's read")
	assert.Equal(t, "Bearer good", modelReads[0].header.Get("Authorization"))
	assert.Len(t, batchRequests, 1)
}

func TestBatchCheckMerge_SetStoreIdDuringTheCallDoesNotSplitIt(t *testing.T) {
	server := newFakeFgaServer(t)
	release := server.gateModelReads(t)
	client := newMergeTestClient(t, server.server.URL)

	done := make(chan error, 1)
	go func() {
		_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
		done <- err
	}()
	waitForModelRead(t, client.modelCache, mergeReadKey)
	require.NoError(t, client.SetStoreId(mergeOtherStoreId))
	release()

	require.NoError(t, <-done)
	_, batchRequests := server.requests()
	require.Len(t, batchRequests, 1)
	assert.Equal(t, "/stores/"+mergeStoreId+"/batch-check", batchRequests[0].path)
}

func TestBatchCheckMerge_SendsTheHeadersAndConsistency(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)

	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{
		RequestOptions: RequestOptions{Headers: map[string]string{"X-Custom": "1"}},
		Consistency:    fgaSdk.CONSISTENCYPREFERENCE_HIGHER_CONSISTENCY.Ptr(),
	})

	require.NoError(t, err)
	modelReads, batchRequests := server.requests()
	require.Len(t, modelReads, 1)
	require.Len(t, batchRequests, 1)
	assert.Equal(t, "1", modelReads[0].header.Get("X-Custom"))
	assert.Equal(t, "1", batchRequests[0].header.Get("X-Custom"))
	assert.Equal(t, fgaSdk.CONSISTENCYPREFERENCE_HIGHER_CONSISTENCY, server.sentBodies(t)[0].GetConsistency())
}

func TestBatchCheckMerge_RejectsInvalidCorrelationIds(t *testing.T) {
	for _, id := range []string{"has space", strings.Repeat("x", 37), "é", "a\n", "a.b"} {
		t.Run(id, func(t *testing.T) {
			server := newFakeFgaServer(t)
			client := newMergeTestClient(t, server.server.URL)
			checks := mergeTestChecks()
			checks[0].CorrelationId = id

			_, err := mergedBatchCheck(client, checks, BatchCheckOptions{})

			var invalid FgaInvalidError
			require.ErrorAs(t, err, &invalid)
			assert.Equal(t, "CorrelationId", invalid.Param())
			assert.Contains(t, err.Error(), `must match ^[\w\d-]{1,36}$`)
			assert.Equal(t, 0, server.modelReadCount())
			assert.Equal(t, 0, server.batchRequestCount())
		})
	}
}

func TestBatchCheckMerge_AcceptsTheLongestValidCorrelationId(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)
	checks := mergeTestChecks()
	checks[3].CorrelationId = strings.Repeat("A_9-", 9)

	response, err := mergedBatchCheck(client, checks, BatchCheckOptions{})

	require.NoError(t, err)
	assert.Contains(t, response.GetResult(), strings.Repeat("A_9-", 9))
}

func TestBatchCheckMerge_RejectsDuplicateCorrelationIds(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)
	checks := mergeTestChecks()
	checks[1].CorrelationId = "a"

	_, err := mergedBatchCheck(client, checks, BatchCheckOptions{})

	require.EqualError(t, err, "Duplicate CorrelationId (a) provided")
	assert.Equal(t, 0, server.modelReadCount())
	assert.Equal(t, 0, server.batchRequestCount())
}

func TestBatchCheckMerge_RejectsAMissingCorrelationIdBeforeSendingAnything(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)
	checks := mergeTestChecks()
	checks[3].CorrelationId = ""

	_, err := mergedBatchCheck(client, checks, BatchCheckOptions{})

	var invalid FgaInvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, "CorrelationId", invalid.Param())
	assert.EqualError(t, err, `CorrelationId is required: it must match ^[\w\d-]{1,36}$`)
	assert.Equal(t, 0, server.modelReadCount())
	assert.Equal(t, 0, server.batchRequestCount())
}

func TestBatchCheckMerge_NoChecksIsAnError(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)

	_, err := mergedBatchCheck(client, nil, BatchCheckOptions{})

	var required FgaRequiredParamError
	require.ErrorAs(t, err, &required)
	assert.Equal(t, "checks", required.Param())
	assert.Equal(t, 0, server.modelReadCount())
}

func TestBatchCheckMerge_OptionOffIsUnchanged(t *testing.T) {
	// The body BatchCheck sent before MergeEquivalentChecks existed.
	const expectedBody = `{"authorization_model_id":"01GXSA8YR785C4FYS3C0RTG7B1","checks":[` +
		`{"correlation_id":"a","tuple_key":{"object":"document:1","relation":"viewer","user":"user:anne"}},` +
		`{"correlation_id":"b","tuple_key":{"object":"document:1","relation":"can_view","user":"user:anne"}},` +
		`{"correlation_id":"c","tuple_key":{"object":"document:1","relation":"can_share","user":"user:anne"}},` +
		`{"correlation_id":"d","tuple_key":{"object":"document:1","relation":"editor","user":"user:anne"}}]}`

	for name, option := range map[string]*bool{"nil": nil, "false": fgaSdk.ToPtr(false)} {
		t.Run(name, func(t *testing.T) {
			server := newFakeFgaServer(t)
			client := newMergeTestClient(t, server.server.URL)
			meter := recordMetrics(t, client)

			response, err := client.BatchCheck(context.Background()).
				Body(ClientBatchCheckRequest{Checks: mergeTestChecks()}).
				Options(BatchCheckOptions{MergeEquivalentChecks: option}).
				Execute()

			require.NoError(t, err)
			assert.Equal(t, 0, server.modelReadCount())
			_, batchRequests := server.requests()
			require.Len(t, batchRequests, 1)
			assert.Equal(t, expectedBody, strings.TrimSpace(string(batchRequests[0].body)))
			assert.Equal(t, map[string]bool{"a": true, "b": false, "c": false, "d": false}, allowedByID(t, response))
			assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_MODEL_CACHE_LOOKUP))
			assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED))
		})
	}
}

// failModelReads makes model reads fail with err before they reach the server.
type failModelReads struct {
	base http.RoundTripper
	err  error
}

func (f *failModelReads) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodGet && strings.Contains(request.URL.Path, "/authorization-models/") {
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return nil, f.err
	}
	return f.base.RoundTrip(request)
}

type fallbackCase struct {
	name        string
	status      int    // model read status, 0 for none
	body        string // model read body
	transport   error  // fails the model read before it reaches the server
	wantStatus  string // the fallback's status attribute, "" for none
	wantInError string
}

var fallbackCases = []fallbackCase{
	{name: "429", status: http.StatusTooManyRequests, body: `{"code":"rate_limit_exceeded","message":"slow down"}`, wantStatus: "429"},
	{name: "500", status: http.StatusInternalServerError, body: `{"code":"internal_error","message":"boom"}`, wantStatus: "500"},
	{name: "503", status: http.StatusServiceUnavailable, body: `{"code":"internal_error","message":"busy"}`, wantStatus: "503"},
	{name: "other 404", status: http.StatusNotFound, body: `{"code":"undefined_endpoint","message":"no"}`, wantStatus: "404"},
	{name: "other 400", status: http.StatusBadRequest, body: `{"code":"validation_error","message":"no"}`, wantStatus: "400"},
	{name: "401", status: http.StatusUnauthorized, body: `{"code":"unauthenticated","message":"no"}`, wantStatus: "401"},
	{name: "403", status: http.StatusForbidden, body: `{"code":"forbidden","message":"no"}`, wantStatus: "403"},
	{name: "timeout", transport: os.ErrDeadlineExceeded, wantInError: "i/o timeout"},
	{name: "connection reset", transport: errors.New("connection reset by peer"), wantInError: "connection reset"},
	{name: "empty model response", body: `{}`, wantInError: "empty"},
	{name: "null model", body: `{"authorization_model": null}`, wantInError: "empty"},
	{name: "model that can't be decoded", body: `{"authorization_model": {"type_definitions": "nope"}}`},
	{name: "body that isn't JSON", body: `not json`},
	{name: "type definition without a type", body: `{"authorization_model": {"type_definitions": [{"relations": {}}]}}`, wantInError: "has no type"},
}

func newFallbackServerAndClient(t *testing.T, tc fallbackCase, options ...mergeClientOption) (*fakeFgaServer, *OpenFgaClient) {
	t.Helper()
	server := newFakeFgaServer(t)
	server.modelStatus = tc.status
	server.modelBody = tc.body
	if tc.transport != nil {
		transport := &http.Transport{}
		t.Cleanup(transport.CloseIdleConnections)
		options = append(options, withTransport(&failModelReads{base: transport, err: tc.transport}))
	}
	return server, newMergeTestClient(t, server.server.URL, options...)
}

func TestBatchCheckMerge_SendsUnmergedWhenTheModelCannotBeRead(t *testing.T) {
	for _, tc := range fallbackCases {
		t.Run(tc.name, func(t *testing.T) {
			server, client := newFallbackServerAndClient(t, tc, withDebug())
			client.modelCache.now = newTestClock().Now // the failure stays remembered
			logs := recordLogs(t)
			meter := recordMetrics(t, client)

			first, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
			require.NoError(t, err)
			second, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
			require.NoError(t, err)

			// The second call doesn't read again while the failure is remembered. Both are
			// sent unmerged.
			if tc.transport == nil {
				assert.Equal(t, 1, server.modelReadCount())
			}
			assert.Equal(t, append(append([]sentCheck{}, unmergedSent...), unmergedSent...), server.sentChecks(t))
			for _, response := range []*fgaSdk.BatchCheckResponse{first, second} {
				assert.Equal(t, map[string]bool{"a": true, "b": false, "c": false, "d": false}, allowedByID(t, response))
			}

			// One log line per failed read, with the store, model and status.
			logged := logs.fallbackLogs()
			require.Len(t, logged, 1)
			for _, line := range logged {
				assert.Equal(t, "merge_equivalent_checks: couldn't read the authorization model. Sending checks unmerged.", line["msg"])
				assert.Equal(t, mergeStoreId, line["store_id"])
				assert.Equal(t, mergeModelId, line["authorization_model_id"])
				if tc.wantStatus != "" {
					assert.Equal(t, tc.wantStatus, line["status"])
				} else {
					assert.NotContains(t, line, "status")
				}
				assert.Contains(t, line["error"], tc.wantInError)
			}

			fallbacks := meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK)
			require.Len(t, fallbacks, 2)
			expectedAttrs := mergeTestAttributes
			if tc.wantStatus != "" {
				expectedAttrs = withAttributes(map[string]string{telemetry.ATTR_HTTP_RESPONSE_STATUS_CODE: tc.wantStatus})
			}
			assert.Equal(t, []counterAdd{{value: 1, attrs: expectedAttrs}, {value: 1, attrs: expectedAttrs}}, fallbacks)
			unmerged := counterAdd{value: 4, attrs: mergeTestAttributes}
			assert.Equal(t, []counterAdd{unmerged, unmerged}, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT))
		})
	}
}

func TestBatchCheckMerge_DoesNotRetryTheModelRead(t *testing.T) {
	for _, tc := range fallbackCases[:3] {
		t.Run(tc.name, func(t *testing.T) {
			server, client := newFallbackServerAndClient(t, tc, withRetries(3))
			// The first BatchCheck request is rate limited, and retried with the client's settings.
			server.batchStatus = func(n int) int {
				if n == 1 {
					return http.StatusTooManyRequests
				}
				return 0
			}

			response, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})

			require.NoError(t, err)
			assert.Equal(t, 1, server.modelReadCount())
			assert.Equal(t, 2, server.batchRequestCount())
			assert.Len(t, response.GetResult(), 4)
		})
	}
}

func TestBatchCheckMerge_DoesNotRetryAModelReadThatFailsInTransit(t *testing.T) {
	var reads atomic.Int32
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	counting := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if strings.Contains(request.URL.Path, "/authorization-models/") {
			reads.Add(1)
			return nil, errors.New("connection reset by peer")
		}
		return transport.RoundTrip(request)
	})
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL, withRetries(3), withTransport(counting))

	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})

	require.NoError(t, err)
	assert.Equal(t, int32(1), reads.Load())
	assert.Equal(t, unmergedSent, server.sentChecks(t))
}

// While model reads fail with a 401, 403, 429 or 5xx, calls don't each read the model again.
// A 401 or 403 is remembered for 5 minutes, whatever its Retry-After.
func TestBatchCheckMerge_RemembersAFailedModelRead(t *testing.T) {
	testCases := []struct {
		name       string
		status     int
		retryAfter string
		window     time.Duration
	}{
		{name: "429 with Retry-After", status: http.StatusTooManyRequests, retryAfter: "30", window: 30 * time.Second},
		{name: "503 with Retry-After", status: http.StatusServiceUnavailable, retryAfter: "2", window: 2 * time.Second},
		{name: "Retry-After over the cap", status: http.StatusTooManyRequests, retryAfter: "3600", window: maxModelReadFailureTTL},
		{name: "no Retry-After", status: http.StatusInternalServerError, window: modelReadFailureTTL},
		{name: "401 with Retry-After", status: http.StatusUnauthorized, retryAfter: "2", window: modelReadNoAccessTTL},
		{name: "403", status: http.StatusForbidden, window: modelReadNoAccessTTL},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server := newFakeFgaServer(t)
			server.modelStatus = tc.status
			server.modelBody = `{"code":"internal_error","message":"busy"}`
			server.modelRetryAfter = tc.retryAfter
			client := newMergeTestClient(t, server.server.URL, withDebug())
			clock := newTestClock()
			client.modelCache.now = clock.Now
			logs := recordLogs(t)
			meter := recordMetrics(t, client)

			// One read for the first call, none for a call just before the window ends.
			_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
			require.NoError(t, err)
			clock.Advance(tc.window - time.Millisecond)
			_, err = mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
			require.NoError(t, err)
			assert.Equal(t, 1, server.modelReadCount())

			// Once it ends, the next call reads again, and merges.
			server.mu.Lock()
			server.modelStatus = 0
			server.modelBody = `{"authorization_model": ` + mergeTestModel + `}`
			server.mu.Unlock()
			clock.Advance(time.Millisecond)
			_, err = mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
			require.NoError(t, err)
			assert.Equal(t, 2, server.modelReadCount())

			assert.Equal(t, append(append(append([]sentCheck{}, unmergedSent...), unmergedSent...), sentCheck{"merged-1", "viewer"}, sentCheck{"d", "editor"}), server.sentChecks(t))
			assert.Len(t, logs.fallbackLogs(), 1, "one log line per failed read")
			fallback := counterAdd{value: 1, attrs: withAttributes(map[string]string{telemetry.ATTR_HTTP_RESPONSE_STATUS_CODE: strconv.Itoa(tc.status)})}
			assert.Equal(t, []counterAdd{fallback, fallback}, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
			miss := counterAdd{value: 1, attrs: withAttributes(map[string]string{telemetry.ATTR_FGA_CLIENT_MODEL_CACHE_RESULT: "miss"})}
			assert.Equal(t, []counterAdd{miss, miss, miss}, meter.adds(telemetry.METRIC_COUNTER_MODEL_CACHE_LOOKUP))
		})
	}
}

func isAllowed(result fgaSdk.BatchCheckSingleResult) bool {
	return result.GetAllowed()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// sharedListContext returns a context whose value is a list holding the same list twice,
// built up levels deep: levels slices in Go, but 2^levels leaves in JSON.
func sharedListContext(levels int) *map[string]interface{} {
	var value any = "leaf"
	for range levels {
		value = []any{value, value}
	}
	return &map[string]interface{}{"value": value}
}

// Resolve compares a context by its json.Marshal encoding, which costs the same as sending
// it, so a context built from shared references merges like any exact repeat.
func TestBatchCheckMerge_MergesAContextBuiltFromSharedReferences(t *testing.T) {
	// 2^16 leaves in JSON, quick to encode.
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)
	checks := []ClientBatchCheckItem{
		{User: "user:anne", Relation: "viewer", Object: "document:1", CorrelationId: "a", Context: sharedListContext(16)},
		{User: "user:anne", Relation: "viewer", Object: "document:1", CorrelationId: "b", Context: sharedListContext(16)},
	}

	response, err := mergedBatchCheck(client, checks, BatchCheckOptions{})

	require.NoError(t, err)
	assert.Equal(t, []sentCheck{{"merged-1", "viewer"}}, server.sentChecks(t))
	assert.Len(t, response.GetResult(), 2)
}

func TestBatchCheckMerge_SendsUnmergedWhenGroupingFails(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL, withDebug())
	logs := recordLogs(t)
	meter := recordMetrics(t, client)
	// Resolve panics on nil aliases. Nothing else in the cache would make it fail.
	client.modelCache.mu.Lock()
	client.modelCache.storeLocked(modelCacheKey{mergeStoreId, mergeModelId}, nil)
	client.modelCache.mu.Unlock()

	response, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})

	require.NoError(t, err)
	assert.Equal(t, 0, server.modelReadCount())
	assert.Equal(t, unmergedSent, server.sentChecks(t))
	assert.Equal(t, map[string]bool{"a": true, "b": false, "c": false, "d": false}, allowedByID(t, response))
	logged := logs.fallbackLogs()
	require.Len(t, logged, 1)
	assert.Equal(t, "merge_equivalent_checks: couldn't group the checks. Sending checks unmerged.", logged[0]["msg"])
	assert.Contains(t, logged[0]["error"], "panicked")
	assert.Equal(t, []counterAdd{{value: 1, attrs: mergeTestAttributes}}, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
}

// Why checks are sent unmerged is logged only with the client's Debug on.
func TestBatchCheckMerge_LogsAFallbackOnlyWithDebugOn(t *testing.T) {
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug %v", debug), func(t *testing.T) {
			server := newFakeFgaServer(t)
			server.modelStatus = http.StatusTooManyRequests
			server.modelBody = `{"code":"rate_limit_exceeded","message":"slow down"}`
			var options []mergeClientOption
			if debug {
				options = append(options, withDebug())
			}
			client := newMergeTestClient(t, server.server.URL, options...)
			logs := recordLogs(t)

			// A model read that fails, then checks that can't be grouped: Resolve panics on nil
			// aliases.
			_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
			require.NoError(t, err)
			client.modelCache.mu.Lock()
			client.modelCache.storeLocked(modelCacheKey{mergeStoreId, mergeModelId}, nil)
			client.modelCache.mu.Unlock()
			_, err = mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
			require.NoError(t, err)

			assert.Equal(t, append(append([]sentCheck{}, unmergedSent...), unmergedSent...), server.sentChecks(t))
			if !debug {
				assert.Empty(t, logs.all())
				return
			}
			assert.Regexp(t, `merge_equivalent_checks: couldn't read the authorization model\. Sending checks unmerged\. `+
				`store_id=`+mergeStoreId+` authorization_model_id=`+mergeModelId+` status=429 error=.*slow down`, logs.all())
			assert.Regexp(t, `merge_equivalent_checks: couldn't group the checks\. Sending checks unmerged\. `+
				`store_id=`+mergeStoreId+` authorization_model_id=`+mergeModelId+` error=equivalentchecks\.Resolve panicked`, logs.all())
			logged := logs.fallbackLogs()
			require.Len(t, logged, 2)
			assert.Equal(t, "429", logged[0]["status"])
			assert.NotContains(t, logged[1], "status")
		})
	}
}

type structContext struct{ Region string }

// Values that aren't plain JSON merge when json.Marshal writes them the same, since that's
// what the SDK sends.
func TestBatchCheckMerge_MergesContextsThatEncodeTheSame(t *testing.T) {
	testCases := map[string]interface{}{
		"time.Time":       time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		"struct":          structContext{Region: "eu"},
		"[]byte":          []byte("eu"),
		"json.RawMessage": json.RawMessage(`"eu"`),
	}
	for name, value := range testCases {
		t.Run(name, func(t *testing.T) {
			server := newFakeFgaServer(t)
			client := newMergeTestClient(t, server.server.URL)
			checks := mergeTestChecks()[:2]
			for i := range checks {
				checkContext := map[string]interface{}{"value": value}
				checks[i].Context = &checkContext
			}

			response, err := mergedBatchCheck(client, checks, BatchCheckOptions{})

			require.NoError(t, err)
			assert.Equal(t, []sentCheck{{"merged-1", "viewer"}}, server.sentChecks(t))
			assert.Len(t, response.GetResult(), 2)
		})
	}
}

type failCase struct {
	name   string
	status int
	body   string
	check  func(t *testing.T, err error)
}

var failCases = []failCase{
	{
		name:   "store doesn't exist",
		status: http.StatusNotFound,
		body:   `{"code":"store_id_not_found","message":"Store not found"}`,
		check: func(t *testing.T, err error) {
			var notFound fgaSdk.FgaApiNotFoundError
			require.ErrorAs(t, err, &notFound)
			assert.Equal(t, fgaSdk.NOTFOUNDERRORCODE_STORE_ID_NOT_FOUND, notFound.ResponseCode())
		},
	},
	{
		name:   "model doesn't exist",
		status: http.StatusBadRequest,
		body:   `{"code":"authorization_model_not_found","message":"Authorization Model not found"}`,
		check: func(t *testing.T, err error) {
			var validation fgaSdk.FgaApiValidationError
			require.ErrorAs(t, err, &validation)
			assert.Equal(t, fgaSdk.ERRORCODE_AUTHORIZATION_MODEL_NOT_FOUND, validation.ResponseCode())
		},
	},
}

func TestBatchCheckMerge_FailsBeforeSendingWhenTheModelReadFailsTheCall(t *testing.T) {
	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			server := newFakeFgaServer(t)
			server.modelStatus = tc.status
			server.modelBody = tc.body
			client := newMergeTestClient(t, server.server.URL, withRetries(3), withDebug())
			logs := recordLogs(t)
			meter := recordMetrics(t, client)

			// Not remembered: each call reads again.
			for range 2 {
				_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
				tc.check(t, err)
			}

			assert.Equal(t, 2, server.modelReadCount())
			assert.Equal(t, 0, server.batchRequestCount())
			assert.Empty(t, logs.fallbackLogs())
			assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
			// Nothing is sent, so neither count changes.
			assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED))
			assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT))
			assert.Len(t, meter.adds(telemetry.METRIC_COUNTER_MODEL_CACHE_LOOKUP), 2)
		})
	}
}

// The executor returns a raw I/O error when a response's body can't be read, before it
// turns the status into an API error. A 401 or 403 still gets its status and 5 minutes.
func TestBatchCheckMerge_AModelReadWhoseBodyCantBeRead(t *testing.T) {
	t.Run("401 or 403", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			server := newFakeFgaServer(t)
			server.modelStatus = status
			server.modelBody = `{"code":"error"`
			server.modelBodyCut = true
			// Debug stays off: with it on, the SDK dumps each response, which reads the body
			// first and returns its error without the response, so the status is lost.
			client := newMergeTestClient(t, server.server.URL)
			clock := newTestClock()
			client.modelCache.now = clock.Now
			meter := recordMetrics(t, client)

			for range 2 {
				_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
				require.NoError(t, err)
				clock.Advance(modelReadNoAccessTTL - time.Millisecond)
			}

			assert.Equal(t, 1, server.modelReadCount(), "status %d", status)
			assert.Equal(t, append(append([]sentCheck{}, unmergedSent...), unmergedSent...), server.sentChecks(t))
			fallback := counterAdd{value: 1, attrs: withAttributes(map[string]string{telemetry.ATTR_HTTP_RESPONSE_STATUS_CODE: strconv.Itoa(status)})}
			assert.Equal(t, []counterAdd{fallback, fallback}, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
		}
	})

	t.Run("503", func(t *testing.T) {
		server := newFakeFgaServer(t)
		server.modelStatus = http.StatusServiceUnavailable
		server.modelBody = `{"code":"error"`
		server.modelBodyCut = true
		client := newMergeTestClient(t, server.server.URL, withDebug())
		logs := recordLogs(t)
		meter := recordMetrics(t, client)

		_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})

		// Like a network error: the error has no status.
		require.NoError(t, err)
		assert.Equal(t, 1, server.modelReadCount())
		assert.Equal(t, unmergedSent, server.sentChecks(t))
		logged := logs.fallbackLogs()
		require.Len(t, logged, 1)
		assert.NotContains(t, logged[0], "status")
		assert.Equal(t, []counterAdd{{value: 1, attrs: mergeTestAttributes}}, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
	})
}

func TestBatchCheckMerge_ACancelledCallReturnsTheContextError(t *testing.T) {
	server := newFakeFgaServer(t)
	release := server.gateModelReads(t)
	client := newMergeTestClient(t, server.server.URL, withDebug())
	logs := recordLogs(t)
	meter := recordMetrics(t, client)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := mergedBatchCheckContext(ctx, client, mergeTestChecks(), BatchCheckOptions{})
		done <- err
	}()
	waitForModelRead(t, client.modelCache, mergeReadKey)
	cancel()

	assert.ErrorIs(t, <-done, context.Canceled)
	release()
	waitForNoRead(t, client.modelCache, mergeReadKey)
	assert.Equal(t, 0, server.batchRequestCount())
	assert.Empty(t, logs.fallbackLogs())
	assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
	assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED))
}

// A call that gives up before the model read returns, for example because its deadline is
// shorter, still fills the cache, so only the first call pays for the read.
func TestBatchCheckMerge_ACallThatGivesUpStillFillsTheCache(t *testing.T) {
	server := newFakeFgaServer(t)
	release := server.gateModelReads(t)
	client := newMergeTestClient(t, server.server.URL)
	meter := recordMetrics(t, client)
	// The first call gives up while its read is held. The read then returns on its own.
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := mergedBatchCheckContext(ctx, client, mergeTestChecks(), BatchCheckOptions{})
		first <- err
	}()
	waitForModelRead(t, client.modelCache, mergeReadKey)
	cancel()
	require.ErrorIs(t, <-first, context.Canceled)
	release()
	waitForNoRead(t, client.modelCache, mergeReadKey)

	for range 4 {
		_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
		require.NoError(t, err)
	}
	assert.Equal(t, 1, server.modelReadCount())
	assert.Len(t, server.sentChecks(t), 8, "each of the 4 calls sends 2 merged checks")
	lookups := meter.adds(telemetry.METRIC_COUNTER_MODEL_CACHE_LOOKUP)
	require.Len(t, lookups, 5)
	for i, lookup := range lookups {
		want := "hit"
		if i == 0 {
			want = "miss"
		}
		assert.Equal(t, want, lookup.attrs[telemetry.ATTR_FGA_CLIENT_MODEL_CACHE_RESULT], i)
	}
}

func TestBatchCheckMerge_ACallWithADoneContextCountsNothing(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL, withDebug())
	meter := recordMetrics(t, client)
	logs := recordLogs(t)
	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	require.NoError(t, err)

	// The model is cached, so nothing waits on the context before sending.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = mergedBatchCheckContext(ctx, client, mergeTestChecks(), BatchCheckOptions{})

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, server.batchRequestCount())
	assert.Len(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED), 1)
	assert.Len(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT), 1)
	assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
	lookups := meter.adds(telemetry.METRIC_COUNTER_MODEL_CACHE_LOOKUP)
	require.Len(t, lookups, 2)
	assert.Equal(t, "hit", lookups[1].attrs[telemetry.ATTR_FGA_CLIENT_MODEL_CACHE_RESULT])
	assert.Empty(t, logs.fallbackLogs())
}

// fakeIssuer is an OAuth2 token issuer.
type fakeIssuer struct {
	server   *httptest.Server
	requests atomic.Int32
	mu       sync.Mutex
	respond  func(w http.ResponseWriter)
}

func newFakeIssuer(t *testing.T, respond func(w http.ResponseWriter)) *fakeIssuer {
	t.Helper()
	issuer := &fakeIssuer{respond: respond}
	issuer.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuer.requests.Add(1)
		issuer.mu.Lock()
		respond := issuer.respond
		issuer.mu.Unlock()
		respond(w)
	}))
	t.Cleanup(issuer.server.Close)
	return issuer
}

func (i *fakeIssuer) setResponse(respond func(w http.ResponseWriter)) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.respond = respond
}

// issueToken issues a token. A token that expires within 10 seconds is renewed for every
// request.
func issueToken(expiresInSeconds int) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"token","token_type":"Bearer","expires_in":%d}`, expiresInSeconds)
	}
}

func issueNoToken(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{}`))
}

func issuerStatus(status int) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
	}
}

func TestBatchCheckMerge_FailsLikeTheOptionOffWhenTheTokenRequestFails(t *testing.T) {
	unreachable := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	unreachableURL := unreachable.URL
	unreachable.Close()

	testCases := []struct {
		name          string
		respond       func(w http.ResponseWriter)
		issuerURL     string
		wantStatus    int
		wantInMessage string
	}{
		{name: "401", respond: issuerStatus(http.StatusUnauthorized), wantStatus: http.StatusUnauthorized},
		{name: "400", respond: issuerStatus(http.StatusBadRequest), wantStatus: http.StatusBadRequest},
		{name: "429", respond: issuerStatus(http.StatusTooManyRequests), wantStatus: http.StatusTooManyRequests},
		{name: "500", respond: issuerStatus(http.StatusInternalServerError), wantStatus: http.StatusInternalServerError},
		{name: "no token in the response", respond: issueNoToken, wantInMessage: "missing access_token"},
		{name: "issuer unreachable", issuerURL: unreachableURL, wantInMessage: "connect"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			for _, merge := range []bool{false, true} {
				server := newFakeFgaServer(t)
				issuerURL := tc.issuerURL
				if issuerURL == "" {
					issuerURL = newFakeIssuer(t, tc.respond).server.URL
				}
				client := newMergeTestClient(t, server.server.URL, withTokenIssuer(issuerURL), withRetries(1), withDebug())
				logs := recordLogs(t)
				meter := recordMetrics(t, client)

				_, err := client.BatchCheck(context.Background()).
					Body(ClientBatchCheckRequest{Checks: mergeTestChecks()}).
					Options(BatchCheckOptions{MergeEquivalentChecks: fgaSdk.ToPtr(merge)}).
					Execute()

				var tokenErr *oauth2.TokenError
				require.ErrorAs(t, err, &tokenErr, "merge=%v", merge)
				var retrieveErr *oauth2.RetrieveError
				if tc.wantStatus != 0 {
					require.ErrorAs(t, err, &retrieveErr)
					assert.Equal(t, tc.wantStatus, retrieveErr.Response.StatusCode)
				} else {
					assert.Contains(t, err.Error(), tc.wantInMessage)
				}
				assert.Equal(t, 0, server.modelReadCount(), "merge=%v", merge)
				assert.Equal(t, 0, server.batchRequestCount(), "merge=%v", merge)
				assert.Empty(t, logs.fallbackLogs())
				assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
				if merge {
					assert.Len(t, client.modelCache.failures, 1, "the token failure is remembered")
				}
			}
		})
	}
}

// A token failure is remembered for modelReadFailureTTL. Calls meanwhile skip the read and its
// token request, and request a token only for BatchCheck, as with the option off.
func TestBatchCheckMerge_RemembersATokenFailureBriefly(t *testing.T) {
	var tokenErr *oauth2.TokenError
	callWithTheOptionOff := func() int32 {
		server := newFakeFgaServer(t)
		issuer := newFakeIssuer(t, issuerStatus(http.StatusTooManyRequests))
		client := newMergeTestClient(t, server.server.URL, withTokenIssuer(issuer.server.URL))
		_, err := client.BatchCheck(context.Background()).Body(ClientBatchCheckRequest{Checks: mergeTestChecks()}).Execute()
		require.ErrorAs(t, err, &tokenErr)
		return issuer.requests.Load()
	}
	off := callWithTheOptionOff()

	server := newFakeFgaServer(t)
	issuer := newFakeIssuer(t, issuerStatus(http.StatusTooManyRequests))
	client := newMergeTestClient(t, server.server.URL, withTokenIssuer(issuer.server.URL), withDebug())
	clock := newTestClock()
	client.modelCache.now = clock.Now
	logs := recordLogs(t)
	meter := recordMetrics(t, client)

	// The first call's read requests a token, then BatchCheck does.
	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	require.ErrorAs(t, err, &tokenErr)
	assert.Equal(t, 2*off, issuer.requests.Load())

	// Just before the window ends, a call goes straight to BatchCheck.
	clock.Advance(modelReadFailureTTL - time.Millisecond)
	_, err = mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	require.ErrorAs(t, err, &tokenErr)
	assert.Equal(t, 3*off, issuer.requests.Load())

	// Once it ends, the next call reads the model again, and merges.
	issuer.setResponse(issueToken(3600))
	clock.Advance(time.Millisecond)
	_, err = mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, server.modelReadCount())
	assert.Equal(t, []sentCheck{{"merged-1", "viewer"}, {"d", "editor"}}, server.sentChecks(t))

	assert.Empty(t, logs.fallbackLogs())
	assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
	miss := counterAdd{value: 1, attrs: withAttributes(map[string]string{telemetry.ATTR_FGA_CLIENT_MODEL_CACHE_RESULT: "miss"})}
	assert.Equal(t, []counterAdd{miss, miss, miss}, meter.adds(telemetry.METRIC_COUNTER_MODEL_CACHE_LOOKUP))
}

// The model read isn't retried, so its token request isn't either. A token failure it gets
// sends the checks unmerged, and BatchCheck's own retries can still get a token.
func TestBatchCheckMerge_ATransientTokenFailureDoesNotFailTheCall(t *testing.T) {
	for _, merge := range []bool{false, true} {
		t.Run(fmt.Sprintf("merge=%v", merge), func(t *testing.T) {
			// The first token request fails with a 400 for both ways of sending the client's
			// credentials, and the next one gets a token.
			var tokenRequests atomic.Int32
			issuer := newFakeIssuer(t, func(w http.ResponseWriter) {
				if tokenRequests.Add(1) <= 2 {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				issueToken(3600)(w)
			})
			server := newFakeFgaServer(t)
			client := newMergeTestClient(t, server.server.URL, withTokenIssuer(issuer.server.URL), withRetries(2), withDebug())
			clock := newTestClock()
			client.modelCache.now = clock.Now
			logs := recordLogs(t)
			meter := recordMetrics(t, client)

			response, err := client.BatchCheck(context.Background()).
				Body(ClientBatchCheckRequest{Checks: mergeTestChecks()}).
				Options(BatchCheckOptions{MergeEquivalentChecks: fgaSdk.ToPtr(merge)}).
				Execute()

			require.NoError(t, err)
			assert.Equal(t, map[string]bool{"a": true, "b": false, "c": false, "d": false}, allowedByID(t, response))
			assert.Equal(t, unmergedSent, server.sentChecks(t))
			assert.Equal(t, 0, server.modelReadCount())
			assert.Empty(t, logs.fallbackLogs())
			assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
			if !merge {
				return
			}
			// Once the token failure is no longer remembered, the next call reads the model and
			// merges.
			clock.Advance(modelReadFailureTTL)
			_, err = mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
			require.NoError(t, err)
			assert.Equal(t, 1, server.modelReadCount())
			assert.Equal(t, append(append([]sentCheck{}, unmergedSent...), sentCheck{"merged-1", "viewer"}, sentCheck{"d", "editor"}), server.sentChecks(t))
		})
	}
}

// tokenFailureRun is what one BatchCheck call did when its token request failed.
type tokenFailureRun struct {
	err            error
	issuerRequests int32
	modelReads     int
	batchRequests  int
	logged         int
	fallbacks      int
}

// issuerHandler answers a token request. release is closed when the test ends.
type issuerHandler func(w http.ResponseWriter, r *http.Request, release <-chan struct{})

// runWithFailingIssuer makes one BatchCheck call, with the option off or on, against a token
// issuer that answers with handle.
func runWithFailingIssuer(t *testing.T, merge bool, handle issuerHandler, options ...mergeClientOption) tokenFailureRun {
	t.Helper()
	release := make(chan struct{})
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		handle(w, r, release)
	}))
	t.Cleanup(issuer.Close)
	// Runs before issuer.Close, so a handler that waits for release can return.
	t.Cleanup(func() { close(release) })

	// Token requests are counted when the client sends them, not when the issuer gets them,
	// so a request that times out before the issuer's handler runs still counts.
	var issuerRequests atomic.Int32
	issuerHost := issuer.Listener.Addr().String()
	countIssuerRequests := func(config *ClientConfiguration) {
		base := config.HTTPClient.Transport
		config.HTTPClient.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Host == issuerHost {
				issuerRequests.Add(1)
			}
			return base.RoundTrip(request)
		})
	}

	server := newFakeFgaServer(t)
	options = append([]mergeClientOption{withTokenIssuer(issuer.URL)}, options...)
	client := newMergeTestClient(t, server.server.URL, append(options, countIssuerRequests, withDebug())...)
	logs := recordLogs(t)
	meter := recordMetrics(t, client)

	_, err := client.BatchCheck(context.Background()).
		Body(ClientBatchCheckRequest{Checks: mergeTestChecks()}).
		Options(BatchCheckOptions{MergeEquivalentChecks: fgaSdk.ToPtr(merge)}).
		Execute()

	return tokenFailureRun{
		err:            err,
		issuerRequests: issuerRequests.Load(),
		modelReads:     server.modelReadCount(),
		batchRequests:  server.batchRequestCount(),
		logged:         len(logs.fallbackLogs()),
		fallbacks:      len(meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK)),
	}
}

// When the HTTP client's Timeout fires, http.Client replaces the *oauth2.TokenError with an
// error that keeps only its message. The call must still fail like it does with the option
// off, not fall back to sending the checks unmerged.
func TestBatchCheckMerge_FailsLikeTheOptionOffWhenTheTokenRequestTimesOut(t *testing.T) {
	testCases := []struct {
		name           string
		handle         issuerHandler
		options        []mergeClientOption
		issuerRequests int32
	}{
		{
			// The token request times out. It's sent once with each way of sending the
			// client's credentials.
			name: "issuer doesn't answer",
			handle: func(w http.ResponseWriter, r *http.Request, release <-chan struct{}) {
				select {
				case <-r.Context().Done():
				case <-release:
				}
			},
			options:        []mergeClientOption{withClientTimeout(50 * time.Millisecond), withRetries(0)},
			issuerRequests: 2,
		},
		{
			// Each token request gets a 503 at once, but with the retries in between, getting
			// a token takes longer than the client's timeout.
			name: "issuer answers 503",
			handle: func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) {
				w.WriteHeader(http.StatusServiceUnavailable)
			},
			options: []mergeClientOption{withClientTimeout(20 * time.Millisecond), func(config *ClientConfiguration) {
				config.RetryParams = &fgaSdk.RetryParams{MaxRetry: 1, MinWaitInMs: 30}
			}},
			issuerRequests: 4,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			off := runWithFailingIssuer(t, false, tc.handle, tc.options...)
			on := runWithFailingIssuer(t, true, tc.handle, tc.options...)

			for name, run := range map[string]tokenFailureRun{"off": off, "on": on} {
				var urlErr *url.Error
				require.ErrorAs(t, run.err, &urlErr, name)
				assert.True(t, urlErr.Timeout(), name)
				assert.ErrorIs(t, run.err, context.DeadlineExceeded, name)
				var tokenErr *oauth2.TokenError
				assert.False(t, errors.As(run.err, &tokenErr), "%s: http.Client dropped the TokenError", name)
				assert.Equal(t, 0, run.modelReads, name)
				assert.Equal(t, 0, run.batchRequests, name)
				assert.Equal(t, 0, run.logged, name)
				assert.Equal(t, 0, run.fallbacks, name)
			}
			assert.Equal(t, tc.issuerRequests, off.issuerRequests)
			// The model read's one attempt requests a token as BatchCheck's does, then the
			// checks are sent unmerged and BatchCheck requests it as with the option off.
			assert.Equal(t, 2*off.issuerRequests, on.issuerRequests)
			assert.False(t, errors.As(on.err, &noToken{}), "the call returns BatchCheck's own error")
		})
	}
}

// goroutines returns the stack of every goroutine.
func goroutines() []string {
	stacks := make([]byte, 1<<20)
	for {
		n := runtime.Stack(stacks, true)
		if n < len(stacks) {
			return strings.Split(string(stacks[:n]), "\n\n")
		}
		stacks = make([]byte, 2*len(stacks))
	}
}

// liveModelReads counts the goroutines running a model cache read.
func liveModelReads() int {
	reads := 0
	for _, goroutine := range goroutines() {
		if strings.Contains(goroutine, "client.(*modelCache[...]).run(") {
			reads++
		}
	}
	return reads
}

// waitForCallsWaitingForAModelRead returns once n calls wait in lookup for a read in flight.
// The BatchCheck merge tests don't run in parallel, so no other test's calls are counted.
func waitForCallsWaitingForAModelRead(t *testing.T, n int) {
	t.Helper()
	waitFor(t, fmt.Sprintf("%d calls to wait for a model read", n), func() bool {
		waiting := 0
		for _, goroutine := range goroutines() {
			header, _, _ := strings.Cut(goroutine, "\n")
			if strings.Contains(header, "[select") && strings.Contains(goroutine, "client.(*modelCache[...]).lookup(") {
				waiting++
			}
		}
		return waiting == n
	})
}

// waitForNoModelReads returns once no goroutine runs a model cache read, or fails the test
// after 10 seconds.
func waitForNoModelReads(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for liveModelReads() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d model reads still running", liveModelReads())
		}
		runtime.Gosched()
	}
}

// The token source ignores the request's context and holds its lock while it waits for the
// issuer. Calls that give up must not each leave a model read behind.
func TestBatchCheckMerge_OneModelReadWhileTheTokenIssuerStalls(t *testing.T) {
	const calls = 20
	recovered := make(chan struct{})
	var recoverOnce sync.Once
	recoverIssuer := func() { recoverOnce.Do(func() { close(recovered) }) }
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-recovered
		issueToken(3600)(w)
	}))
	t.Cleanup(issuer.Close)
	t.Cleanup(recoverIssuer) // runs first, so the issuer's handler can return
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL, withTokenIssuer(issuer.URL))

	for range calls {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := mergedBatchCheckContext(ctx, client, mergeTestChecks(), BatchCheckOptions{})
			done <- err
		}()
		waitForModelRead(t, client.modelCache, mergeReadKey)
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	}
	t.Logf("model reads running after %d cancelled calls: %d", calls, liveModelReads())
	assert.Equal(t, 1, liveModelReads(), "one read per model, however many calls gave up")

	// Once the issuer recovers, that read gets its token, reads the model and keeps it.
	recoverIssuer()
	waitForNoModelReads(t)
	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, server.modelReadCount())
	assert.Equal(t, []sentCheck{{"merged-1", "viewer"}, {"d", "editor"}}, server.sentChecks(t))
}

// The call that started a read for a missing store or model fails with its error. A call that
// shared the read sends its checks unmerged, so its own request decides, as with the option off.
func TestBatchCheckMerge_ACallThatSharedAReadThatFailsTheCallSendsUnmerged(t *testing.T) {
	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			server := newFakeFgaServer(t)
			server.modelStatus = tc.status
			server.modelBody = tc.body
			release := server.gateModelReads(t)
			client := newMergeTestClient(t, server.server.URL, withDebug())
			logs := recordLogs(t)
			meter := recordMetrics(t, client)

			first := make(chan error, 1)
			go func() {
				_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
				first <- err
			}()
			waitForModelRead(t, client.modelCache, mergeReadKey)
			second := make(chan *fgaSdk.BatchCheckResponse, 1)
			go func() {
				response, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
				assert.NoError(t, err)
				second <- response
			}()
			waitForCallsWaitingForAModelRead(t, 2)
			release()

			tc.check(t, <-first)
			assert.Equal(t, map[string]bool{"a": true, "b": false, "c": false, "d": false}, allowedByID(t, <-second))
			assert.Equal(t, 1, server.modelReadCount())
			assert.Equal(t, unmergedSent, server.sentChecks(t))
			assert.Empty(t, logs.fallbackLogs())
			assert.Equal(t, []counterAdd{{value: 1, attrs: withAttributes(map[string]string{
				telemetry.ATTR_HTTP_RESPONSE_STATUS_CODE: strconv.Itoa(tc.status),
			})}}, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
			assert.Empty(t, client.modelCache.failures)
		})
	}
}

// Credentials can be in a header other than Authorization, so calls with different ones can
// share a read. A call with a good key that shares a read with a bad key's 401 isn't failed.
// The 401 is remembered for their shared read key, so the good key's calls send unmerged too.
func TestBatchCheckMerge_ACallIsNotFailedByTheCredentialsOfASharedRead(t *testing.T) {
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	server := newFakeFgaServer(t)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") == "good" {
			server.handle(w, r)
			return
		}
		if r.Method == http.MethodGet {
			server.mu.Lock()
			server.modelReads = append(server.modelReads, recordedRequest{path: r.URL.Path, header: r.Header.Clone()})
			server.mu.Unlock()
			<-gate
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":"unauthenticated","message":"bad key"}`))
	}))
	t.Cleanup(api.Close)
	client := newMergeTestClient(t, api.URL, withDebug())
	clock := newTestClock()
	client.modelCache.now = clock.Now
	logs := recordLogs(t)
	meter := recordMetrics(t, client)
	withKey := func(key string) BatchCheckOptions {
		return BatchCheckOptions{RequestOptions: RequestOptions{Headers: map[string]string{"X-Api-Key": key}}}
	}

	bad := make(chan error, 1)
	go func() {
		_, err := mergedBatchCheck(client, mergeTestChecks(), withKey("bad"))
		bad <- err
	}()
	waitForModelRead(t, client.modelCache, mergeReadKey)
	good := make(chan error, 1)
	go func() {
		_, err := mergedBatchCheck(client, mergeTestChecks(), withKey("good"))
		good <- err
	}()
	waitForCallsWaitingForAModelRead(t, 2)
	release()

	// The bad call's own BatchCheck request gets the 401, as with the option off.
	var auth fgaSdk.FgaApiAuthenticationError
	require.ErrorAs(t, <-bad, &auth)
	require.NoError(t, <-good)
	assert.Equal(t, 1, server.modelReadCount(), "the good call shared the bad call's read")
	assert.Equal(t, unmergedSent, server.sentChecks(t))
	assert.Len(t, logs.fallbackLogs(), 1)
	fallback := counterAdd{value: 1, attrs: withAttributes(map[string]string{telemetry.ATTR_HTTP_RESPONSE_STATUS_CODE: "401"})}
	assert.Equal(t, []counterAdd{fallback, fallback}, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))

	// Within 5 minutes, a good call skips the read. After that, it reads the model and merges.
	clock.Advance(modelReadNoAccessTTL - time.Millisecond)
	_, err := mergedBatchCheck(client, mergeTestChecks(), withKey("good"))
	require.NoError(t, err)
	assert.Equal(t, 1, server.modelReadCount())
	clock.Advance(time.Millisecond)
	_, err = mergedBatchCheck(client, mergeTestChecks(), withKey("good"))
	require.NoError(t, err)
	assert.Equal(t, 2, server.modelReadCount())
	assert.Equal(t, append(append(append([]sentCheck{}, unmergedSent...), unmergedSent...), sentCheck{"merged-1", "viewer"}, sentCheck{"d", "editor"}), server.sentChecks(t))
}

// Calls that share a read that gets a 401 or 403 all send their checks unmerged, and each
// records the fallback with the status. The read is logged once, and remembered.
func TestBatchCheckMerge_CallsThatShareA401Or403ReadSendUnmerged(t *testing.T) {
	for _, tc := range fallbackCases {
		if tc.status != http.StatusUnauthorized && tc.status != http.StatusForbidden {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			server := newFakeFgaServer(t)
			server.modelStatus = tc.status
			server.modelBody = tc.body
			release := server.gateModelReads(t)
			client := newMergeTestClient(t, server.server.URL, withDebug())
			logs := recordLogs(t)
			meter := recordMetrics(t, client)

			calls := make(chan *fgaSdk.BatchCheckResponse, 2)
			call := func() {
				response, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
				assert.NoError(t, err)
				calls <- response
			}
			go call()
			waitForModelRead(t, client.modelCache, mergeReadKey)
			go call()
			waitForCallsWaitingForAModelRead(t, 2)
			release()

			for range 2 {
				assert.Equal(t, map[string]bool{"a": true, "b": false, "c": false, "d": false}, allowedByID(t, <-calls))
			}
			assert.Equal(t, 1, server.modelReadCount())
			assert.Equal(t, append(append([]sentCheck{}, unmergedSent...), unmergedSent...), server.sentChecks(t))
			assert.Len(t, logs.fallbackLogs(), 1)
			fallback := counterAdd{value: 1, attrs: withAttributes(map[string]string{telemetry.ATTR_HTTP_RESPONSE_STATUS_CODE: tc.wantStatus})}
			assert.Equal(t, []counterAdd{fallback, fallback}, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
			client.modelCache.mu.Lock()
			assert.Len(t, client.modelCache.failures, 1)
			client.modelCache.mu.Unlock()
		})
	}
}

// A call that waits for a read that gets no token, after the call that started it left,
// sends its checks unmerged. BatchCheck then gets no token either, and nothing is sent.
func TestBatchCheckMerge_ATokenFailureAfterTheCallerLeftFailsTheNextCall(t *testing.T) {
	answer := make(chan struct{})
	var answerOnce sync.Once
	answerIssuer := func() { answerOnce.Do(func() { close(answer) }) }
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-answer
		issuerStatus(http.StatusInternalServerError)(w)
	}))
	t.Cleanup(issuer.Close)
	t.Cleanup(answerIssuer) // runs first, so the issuer's handler can return
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL, withTokenIssuer(issuer.URL), withDebug())
	logs := recordLogs(t)

	ctx, cancel := context.WithCancel(context.Background())
	left := make(chan error, 1)
	go func() {
		_, err := mergedBatchCheckContext(ctx, client, mergeTestChecks(), BatchCheckOptions{})
		left <- err
	}()
	waitForModelRead(t, client.modelCache, mergeReadKey)
	cancel()
	require.ErrorIs(t, <-left, context.Canceled)

	meter := recordMetrics(t, client)
	joined := make(chan error, 1)
	go func() {
		_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
		joined <- err
	}()
	answerIssuer()

	// A call that comes in after the read returns gets its remembered token failure, and ends
	// the same way.
	var tokenErr *oauth2.TokenError
	require.ErrorAs(t, <-joined, &tokenErr)
	assert.Equal(t, 0, server.modelReadCount())
	assert.Equal(t, 0, server.batchRequestCount())
	assert.Empty(t, logs.fallbackLogs())
	assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
}

func TestBatchCheckMerge_TheTokenRequestKeepsTheClientsRetries(t *testing.T) {
	tokenRequests := func(merge bool, maxRetry int) int32 {
		server := newFakeFgaServer(t)
		issuer := newFakeIssuer(t, issuerStatus(http.StatusTooManyRequests))
		client := newMergeTestClient(t, server.server.URL, withTokenIssuer(issuer.server.URL), withRetries(maxRetry))

		_, err := client.BatchCheck(context.Background()).
			Body(ClientBatchCheckRequest{Checks: mergeTestChecks()}).
			Options(BatchCheckOptions{MergeEquivalentChecks: fgaSdk.ToPtr(merge)}).
			Execute()

		var tokenErr *oauth2.TokenError
		require.ErrorAs(t, err, &tokenErr)
		assert.Equal(t, 0, server.modelReadCount())
		return issuer.requests.Load()
	}
	// The token requests the model read adds to those BatchCheck makes with the option off.
	modelRead := func(maxRetry int) int32 {
		return tokenRequests(true, maxRetry) - tokenRequests(false, maxRetry)
	}

	// The read's token request is retried twice. The read itself isn't sent again, which
	// would request a token three times as often again.
	assert.Equal(t, 3*modelRead(0), modelRead(2))
}

func TestBatchCheckMerge_TheNextCallWorksAfterAFailedTokenRequest(t *testing.T) {
	server := newFakeFgaServer(t)
	issuer := newFakeIssuer(t, issuerStatus(http.StatusTooManyRequests))
	client := newMergeTestClient(t, server.server.URL, withTokenIssuer(issuer.server.URL))
	clock := newTestClock()
	client.modelCache.now = clock.Now

	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	var tokenErr *oauth2.TokenError
	require.ErrorAs(t, err, &tokenErr)

	issuer.setResponse(issueToken(3600))
	clock.Advance(modelReadFailureTTL)
	_, err = mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})

	require.NoError(t, err)
	assert.Equal(t, 1, server.modelReadCount())
	assert.Equal(t, []sentCheck{{"merged-1", "viewer"}, {"d", "editor"}}, server.sentChecks(t))
	modelReads, _ := server.requests()
	require.Len(t, modelReads, 1)
	assert.Equal(t, "Bearer token", modelReads[0].header.Get("Authorization"))
}

func TestBatchCheckMerge_FailsWhenTheModelReadCannotRenewTheToken(t *testing.T) {
	server := newFakeFgaServer(t)
	issuer := newFakeIssuer(t, issueToken(1))
	client := newMergeTestClient(t, server.server.URL, withTokenIssuer(issuer.server.URL), withDebug())
	clock := newTestClock()
	client.modelCache.now = clock.Now
	logs := recordLogs(t)
	meter := recordMetrics(t, client)

	// A call with the option off gets a token that's due for renewal by the next request.
	_, err := client.BatchCheck(context.Background()).Body(ClientBatchCheckRequest{Checks: mergeTestChecks()}).Execute()
	require.NoError(t, err)

	issuer.setResponse(issuerStatus(http.StatusTooManyRequests))
	_, err = mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	var tokenErr *oauth2.TokenError
	require.ErrorAs(t, err, &tokenErr)
	assert.Equal(t, 0, server.modelReadCount())
	assert.Empty(t, logs.fallbackLogs())
	assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))

	issuer.setResponse(issueToken(1))
	clock.Advance(modelReadFailureTTL)
	_, err = mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, server.modelReadCount())
}

func TestBatchCheckMerge_SendsUnmergedWhenTheReadFailsAfterGettingAToken(t *testing.T) {
	server := newFakeFgaServer(t)
	server.modelStatus = http.StatusTooManyRequests
	server.modelBody = `{"code":"rate_limit_exceeded","message":"slow down"}`
	issuer := newFakeIssuer(t, issueToken(1))
	client := newMergeTestClient(t, server.server.URL, withTokenIssuer(issuer.server.URL), withDebug())
	logs := recordLogs(t)
	meter := recordMetrics(t, client)

	response, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})

	require.NoError(t, err)
	assert.Equal(t, 1, server.modelReadCount())
	assert.Equal(t, unmergedSent, server.sentChecks(t))
	assert.Len(t, response.GetResult(), 4)
	assert.Len(t, logs.fallbackLogs(), 1)
	assert.Len(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK), 1)
}

func TestBatchCheckMerge_CopiesAnErrorToEveryCheckInTheGroup(t *testing.T) {
	server := newFakeFgaServer(t)
	server.answer = func(item fgaSdk.BatchCheckItem) (fgaSdk.BatchCheckSingleResult, bool) {
		if item.CorrelationId == "merged-1" {
			return fgaSdk.BatchCheckSingleResult{Error: &fgaSdk.CheckError{Message: fgaSdk.ToPtr("boom")}}, true
		}
		return fgaSdk.BatchCheckSingleResult{Allowed: fgaSdk.ToPtr(true)}, true
	}
	client := newMergeTestClient(t, server.server.URL)

	response, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})

	require.NoError(t, err)
	results := response.GetResult()
	for _, id := range []string{"a", "b", "c"} {
		assert.False(t, isAllowed(results[id]), id)
		require.NotNil(t, results[id].Error, id)
		assert.Equal(t, "boom", results[id].Error.GetMessage(), id)
	}
	assert.True(t, isAllowed(results["d"]))
	assert.Nil(t, results["d"].Error)
}

func TestExpandResults_GivesEachCheckItsOwnResult(t *testing.T) {
	t.Parallel()

	checks := mergeTestChecks()
	groups := []equivalentchecks.Group{
		{CorrelationID: "merged-1", Relation: "viewer", Members: []int{0, 1, 2}},
		{CorrelationID: "d", Relation: "editor", Members: []int{3}},
	}
	newResult := func() fgaSdk.BatchCheckSingleResult {
		return fgaSdk.BatchCheckSingleResult{
			Allowed: fgaSdk.ToPtr(true),
			Error: &fgaSdk.CheckError{
				InputError:    fgaSdk.ToPtr(fgaSdk.ERRORCODE_VALIDATION_ERROR),
				InternalError: fgaSdk.ToPtr(fgaSdk.INTERNALERRORCODE_INTERNAL_ERROR),
				Message:       fgaSdk.ToPtr("boom"),
			},
		}
	}
	results := map[string]fgaSdk.BatchCheckSingleResult{"merged-1": newResult()}

	expanded := expandResults(checks, groups, results)

	changed := expanded["a"]
	*changed.Allowed = false
	*changed.Error.InputError = fgaSdk.ERRORCODE_INVALID_USER
	*changed.Error.InternalError = fgaSdk.INTERNALERRORCODE_DEADLINE_EXCEEDED
	*changed.Error.Message = "changed"
	changed.Error.Message = nil
	for _, id := range []string{"b", "c"} {
		assert.Equal(t, newResult(), expanded[id], id)
	}
	assert.Equal(t, newResult(), results["merged-1"], "the server's result doesn't change")

	// A group without a result gives each check its own error too.
	*expanded["d"].Error.Message = "changed"
	missing := expandResults(checks, groups, map[string]fgaSdk.BatchCheckSingleResult{})
	*missing["a"].Error.Message = "changed"
	assert.Equal(t, "No result returned for correlation_id (merged-1)", missing["b"].Error.GetMessage())
}

func TestBatchCheckMerge_AMissingAnswerIsAnErrorAndUnknownAnswersAreIgnored(t *testing.T) {
	server := newFakeFgaServer(t)
	server.answer = func(item fgaSdk.BatchCheckItem) (fgaSdk.BatchCheckSingleResult, bool) {
		return fgaSdk.BatchCheckSingleResult{Allowed: fgaSdk.ToPtr(true)}, item.CorrelationId == "d"
	}
	server.extraResults = map[string]fgaSdk.BatchCheckSingleResult{"unknown": {Allowed: fgaSdk.ToPtr(true)}}
	client := newMergeTestClient(t, server.server.URL)

	response, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})

	require.NoError(t, err)
	results := response.GetResult()
	assert.Len(t, results, 4)
	assert.NotContains(t, results, "unknown")
	for _, id := range []string{"a", "b", "c"} {
		assert.Nil(t, results[id].Allowed, id)
		require.NotNil(t, results[id].Error, id)
		assert.Equal(t, "No result returned for correlation_id (merged-1)", results[id].Error.GetMessage(), id)
	}
	assert.True(t, isAllowed(results["d"]))
}

// failBatchChecksFor fails, before sending it, every BatchCheck request that holds a check
// with one of the correlation IDs.
func failBatchChecksFor(t *testing.T, ids ...string) mergeClientOption {
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	return withTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if strings.HasSuffix(request.URL.Path, "/batch-check") {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				return nil, err
			}
			_ = request.Body.Close()
			for _, id := range ids {
				if strings.Contains(string(body), `"correlation_id":"`+id+`"`) {
					return nil, errors.New("connection refused")
				}
			}
			sent := request.Clone(request.Context())
			sent.Body = io.NopCloser(strings.NewReader(string(body)))
			request = sent
		}
		return transport.RoundTrip(request)
	}))
}

// checks_sent counts the checks of each request the FGA API answered, with results or an
// error, like the JS SDK. A request that never reached it isn't counted.
func TestBatchCheckMerge_CountsTheChecksTheFGAAPIAnswered(t *testing.T) {
	testCases := []struct {
		name        string
		failForIds  []string
		batchStatus int
		sent        []counterAdd
	}{
		{name: "every request answered", sent: []counterAdd{{value: 2, attrs: mergeTestAttributes}}},
		{name: "an HTTP error from the API counts", batchStatus: http.StatusBadRequest, sent: []counterAdd{{value: 2, attrs: mergeTestAttributes}}},
		{name: "a request that failed in transit doesn't count", failForIds: []string{"d"}, sent: []counterAdd{{value: 1, attrs: mergeTestAttributes}}},
		{name: "nothing counts when no request got an answer", failForIds: []string{"merged-1", "d"}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server := newFakeFgaServer(t)
			if tc.batchStatus != 0 {
				server.batchStatus = func(int) int { return tc.batchStatus }
			}
			client := newMergeTestClient(t, server.server.URL, failBatchChecksFor(t, tc.failForIds...))
			meter := recordMetrics(t, client)

			// One request for merged-1 (a, b and c) and one for d.
			_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{MaxBatchSize: fgaSdk.ToPtr(int32(1))})

			if tc.failForIds == nil && tc.batchStatus == 0 {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			assert.Equal(t, []counterAdd{{value: 4, attrs: mergeTestAttributes}}, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED))
			assert.Equal(t, tc.sent, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT))
		})
	}
}

func TestBatchCheckMerge_AFailedRequestFailsTheCallAndChecksAreStillCounted(t *testing.T) {
	server := newFakeFgaServer(t)
	server.batchStatus = func(int) int { return http.StatusBadRequest }
	client := newMergeTestClient(t, server.server.URL)
	meter := recordMetrics(t, client)

	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})

	var validation fgaSdk.FgaApiValidationError
	require.ErrorAs(t, err, &validation)
	assert.Equal(t, []counterAdd{{value: 4, attrs: mergeTestAttributes}}, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED))
	assert.Equal(t, []counterAdd{{value: 2, attrs: mergeTestAttributes}}, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT))
}

func TestBatchCheckMerge_RecordsTelemetry(t *testing.T) {
	server := newFakeFgaServer(t)
	client := newMergeTestClient(t, server.server.URL)
	meter := recordMetrics(t, client)

	for range 2 {
		_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
		require.NoError(t, err)
	}

	assert.Equal(t, []counterAdd{
		{value: 1, attrs: withAttributes(map[string]string{telemetry.ATTR_FGA_CLIENT_MODEL_CACHE_RESULT: "miss"})},
		{value: 1, attrs: withAttributes(map[string]string{telemetry.ATTR_FGA_CLIENT_MODEL_CACHE_RESULT: "hit"})},
	}, meter.adds(telemetry.METRIC_COUNTER_MODEL_CACHE_LOOKUP))
	assert.Equal(t, []counterAdd{{value: 4, attrs: mergeTestAttributes}, {value: 4, attrs: mergeTestAttributes}},
		meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED))
	assert.Equal(t, []counterAdd{{value: 2, attrs: mergeTestAttributes}, {value: 2, attrs: mergeTestAttributes}},
		meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT))
	assert.Empty(t, meter.adds(telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK))
}

func TestBatchCheckMerge_RecordsMetricsWithTheCallsContext(t *testing.T) {
	server := newFakeFgaServer(t)
	server.modelStatus = http.StatusTooManyRequests
	client := newMergeTestClient(t, server.server.URL)
	meter := recordMetrics(t, client)
	type key struct{}
	ctx := context.WithValue(context.Background(), key{}, "call")

	_, err := mergedBatchCheckContext(ctx, client, mergeTestChecks(), BatchCheckOptions{})

	require.NoError(t, err)
	for _, name := range []string{
		telemetry.METRIC_COUNTER_MODEL_CACHE_LOOKUP,
		telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK,
		telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED,
		telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT,
	} {
		contexts := meter.contexts(name)
		require.Len(t, contexts, 1, name)
		assert.Equal(t, "call", contexts[0].Value(key{}), name)
	}
}

func TestFailedModelReadTTL(t *testing.T) {
	t.Parallel()

	apiError := func(status int, retryAfter string) error {
		response := &http.Response{
			StatusCode: status,
			Header:     http.Header{},
			Request:    &http.Request{Method: http.MethodGet, URL: &url.URL{Host: "fga.example"}},
		}
		if retryAfter != "" {
			response.Header.Set("Retry-After", retryAfter)
		}
		if status == http.StatusTooManyRequests {
			return fgaSdk.NewFgaApiRateLimitExceededError("ReadAuthorizationModel", nil, response, nil, mergeStoreId)
		}
		return fgaSdk.NewFgaApiInternalError("ReadAuthorizationModel", nil, response, nil, mergeStoreId)
	}
	testCases := []struct {
		name string
		err  error
		want time.Duration
	}{
		{name: "fails the call", err: failedCall{err: fgaSdk.FgaApiNotFoundError{}}, want: 0},
		{name: "401 or 403", err: noAccess{err: fgaSdk.FgaApiAuthenticationError{}, status: http.StatusUnauthorized}, want: modelReadNoAccessTTL},
		{name: "no token", err: noToken{err: errors.New("oauth2: cannot fetch token")}, want: modelReadFailureTTL},
		{name: "429 with Retry-After", err: apiError(http.StatusTooManyRequests, "30"), want: 30 * time.Second},
		{name: "503 with Retry-After", err: fmt.Errorf("read: %w", apiError(http.StatusServiceUnavailable, "2")), want: 2 * time.Second},
		{name: "Retry-After over the cap", err: apiError(http.StatusTooManyRequests, "3600"), want: maxModelReadFailureTTL},
		{name: "429 without Retry-After", err: apiError(http.StatusTooManyRequests, ""), want: modelReadFailureTTL},
		{name: "network error", err: errors.New("connection reset"), want: modelReadFailureTTL},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, failedModelReadTTL(tc.err))
		})
	}
}

func TestResolveChecks_RecoversFromAPanic(t *testing.T) {
	t.Parallel()

	var aliases *equivalentchecks.Aliases
	groups, err := resolveChecks(aliases, mergeTestChecks())

	require.ErrorAs(t, err, &FgaMergeEquivalentChecksError{})
	assert.Contains(t, err.Error(), "panicked")
	assert.Nil(t, groups)
}

func TestCheckedGroups(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		groups []equivalentchecks.Group
		valid  bool
	}{
		{name: "every check once", groups: []equivalentchecks.Group{{Members: []int{0, 2}}, {Members: []int{1}}}, valid: true},
		{name: "empty group", groups: []equivalentchecks.Group{{Members: []int{0, 1, 2}}, {}}},
		{name: "check twice", groups: []equivalentchecks.Group{{Members: []int{0, 1}}, {Members: []int{1, 2}}}},
		{name: "check missing", groups: []equivalentchecks.Group{{Members: []int{0, 1}}}},
		{name: "out of range", groups: []equivalentchecks.Group{{Members: []int{0, 1, 3}}}},
		{name: "negative", groups: []equivalentchecks.Group{{Members: []int{-1, 0, 1, 2}}}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			groups, err := checkedGroups(tc.groups, 3)
			if tc.valid {
				require.NoError(t, err)
				assert.Equal(t, tc.groups, groups)
			} else {
				assert.ErrorAs(t, err, &FgaMergeEquivalentChecksError{})
				assert.Nil(t, groups)
			}
		})
	}
}

func TestToEquivalentChecks(t *testing.T) {
	t.Parallel()

	checkContext := map[string]interface{}{"a": 1}
	conditionContext := map[string]interface{}{"b": 2}
	checks := []ClientBatchCheckItem{
		{User: "user:anne", Relation: "viewer", Object: "document:1", CorrelationId: "a", Context: &checkContext,
			ContextualTuples: []ClientContextualTupleKey{{User: "user:anne", Relation: "viewer", Object: "document:1",
				Condition: &fgaSdk.RelationshipCondition{Name: "c", Context: &conditionContext}}}},
		{CorrelationId: "b", ContextualTuples: []ClientContextualTupleKey{}},
		{CorrelationId: "c"},
	}

	converted := toEquivalentChecks(checks)

	require.Len(t, converted, 3)
	assert.Equal(t, equivalentchecks.Check{
		CorrelationID: "a", User: "user:anne", Relation: "viewer", Object: "document:1", Context: checkContext,
		ContextualTuples: []equivalentchecks.Tuple{{User: "user:anne", Relation: "viewer", Object: "document:1",
			Condition: &equivalentchecks.Condition{Name: "c", Context: conditionContext}}},
	}, converted[0])
	assert.NotNil(t, converted[1].ContextualTuples, "an empty list stays apart from none")
	assert.Empty(t, converted[1].ContextualTuples)
	assert.Nil(t, converted[2].ContextualTuples)
	assert.Nil(t, converted[2].Context)
}

// The model the shared cases and these tests use encodes and decodes through the SDK's
// own type without losing what Resolve reads.
func TestNewModelAliases(t *testing.T) {
	t.Parallel()

	var response fgaSdk.ReadAuthorizationModelResponse
	require.NoError(t, json.Unmarshal([]byte(`{"authorization_model": `+mergeTestModel+`}`), &response))
	aliases, err := newModelAliases(response.AuthorizationModel)
	require.NoError(t, err)

	groups, err := resolveChecks(aliases, mergeTestChecks())
	require.NoError(t, err)
	assert.Equal(t, []equivalentchecks.Group{
		{CorrelationID: "merged-1", Relation: "viewer", Members: []int{0, 1, 2}},
		{CorrelationID: "d", Relation: "editor", Members: []int{3}},
	}, groups)

	_, err = newModelAliases(nil)
	assert.ErrorAs(t, err, &FgaMergeEquivalentChecksError{})
	assert.EqualError(t, err, "the authorization model response is empty")

	// A model decoded from JSON always encodes again, but one built in code might not.
	unencodable := &fgaSdk.AuthorizationModel{TypeDefinitions: []fgaSdk.TypeDefinition{{
		Type:      "document",
		Relations: &map[string]fgaSdk.Userset{"viewer": {This: &map[string]interface{}{"x": math.NaN()}}},
	}}}
	_, err = newModelAliases(unencodable)
	assert.ErrorAs(t, err, &FgaMergeEquivalentChecksError{})
	var unsupported *json.UnsupportedValueError
	assert.ErrorAs(t, err, &unsupported)

	// A model the equivalentchecks package can't read.
	_, err = newModelAliases(&fgaSdk.AuthorizationModel{TypeDefinitions: []fgaSdk.TypeDefinition{{}}})
	assert.ErrorAs(t, err, &FgaMergeEquivalentChecksError{})
	assert.ErrorContains(t, err, "couldn't work out the authorization model's aliases: ")
}

// customMetrics is an app's own telemetry.MetricsInterface. The merge metrics are only on
// *telemetry.Metrics, so they aren't recorded with it.
type customMetrics struct {
	telemetry.MetricsInterface
}

func TestBatchCheckMerge_WorksWithACustomMetricsImplementation(t *testing.T) {
	server := newFakeFgaServer(t)
	server.modelStatus = http.StatusTooManyRequests
	client := newMergeTestClient(t, server.server.URL)
	meter := recordMetrics(t, client)
	instance := telemetry.Get(telemetry.TelemetryFactoryParameters{Configuration: client.GetConfig().Telemetry})
	builtIn := instance.Metrics
	instance.Metrics = customMetrics{builtIn}
	t.Cleanup(func() { instance.Metrics = builtIn })

	// The first call falls back, the second merges once the failure is no longer remembered.
	clock := newTestClock()
	client.modelCache.now = clock.Now
	_, err := mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	require.NoError(t, err)
	server.mu.Lock()
	server.modelStatus = 0
	server.mu.Unlock()
	clock.Advance(modelReadFailureTTL)
	_, err = mergedBatchCheck(client, mergeTestChecks(), BatchCheckOptions{})
	require.NoError(t, err)

	assert.Equal(t, append(append([]sentCheck{}, unmergedSent...), sentCheck{"merged-1", "viewer"}, sentCheck{"d", "editor"}), server.sentChecks(t))
	for _, name := range []string{
		telemetry.METRIC_COUNTER_MODEL_CACHE_LOOKUP,
		telemetry.METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK,
		telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED,
		telemetry.METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT,
	} {
		assert.Empty(t, meter.adds(name), name)
	}
	// The app's implementation still gets the SDK's other metrics.
	assert.NotEmpty(t, meter.adds(telemetry.METRIC_COUNTER_REQUEST_COUNT))
}
