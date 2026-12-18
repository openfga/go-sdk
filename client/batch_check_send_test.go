package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fgaSdk "github.com/openfga/go-sdk"
)

// Like the rest of this package's tests, these don't run in parallel: other tests swap
// http.DefaultTransport with httpmock. The client here has its own transport.

// sendOutcomeTransport fails, before sending it, every BatchCheck request whose first check's
// correlation ID starts with "unsent".
type sendOutcomeTransport struct {
	base http.RoundTripper
}

func (s sendOutcomeTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	_ = request.Body.Close()
	var batch fgaSdk.BatchCheckRequest
	if err := json.Unmarshal(body, &batch); err == nil && len(batch.Checks) > 0 &&
		strings.HasPrefix(batch.Checks[0].CorrelationId, "unsent") {
		return nil, errors.New("connection refused")
	}
	sent := request.Clone(request.Context())
	sent.Body = io.NopCloser(bytes.NewReader(body))
	return s.base.RoundTrip(sent)
}

// newSendOutcomeClient returns a client whose server answers each BatchCheck request by its
// first check's correlation ID: a 400 for "api-error", results for anything else.
func newSendOutcomeClient(t *testing.T) *OpenFgaClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var batch fgaSdk.BatchCheckRequest
		_ = json.NewDecoder(r.Body).Decode(&batch)
		w.Header().Set("Content-Type", "application/json")
		if len(batch.Checks) > 0 && strings.HasPrefix(batch.Checks[0].CorrelationId, "api-error") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"validation_error","message":"invalid"}`))
			return
		}
		results := map[string]fgaSdk.BatchCheckSingleResult{}
		for _, check := range batch.Checks {
			results[check.CorrelationId] = fgaSdk.BatchCheckSingleResult{Allowed: fgaSdk.ToPtr(true)}
		}
		_ = json.NewEncoder(w).Encode(fgaSdk.BatchCheckResponse{Result: &results})
	}))
	t.Cleanup(server.Close)
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)

	client, err := NewSdkClient(&ClientConfiguration{
		ApiUrl:      server.URL,
		StoreId:     "01YCP46JKYM8FJCQ37NMBYHE5X",
		HTTPClient:  &http.Client{Transport: sendOutcomeTransport{base: transport}},
		RetryParams: &fgaSdk.RetryParams{MaxRetry: 0, MinWaitInMs: 1},
	})
	require.NoError(t, err)
	return client
}

func checksWithIds(ids ...string) []ClientBatchCheckItem {
	checks := make([]ClientBatchCheckItem, len(ids))
	for i, id := range ids {
		checks[i] = ClientBatchCheckItem{User: "user:anne", Relation: "viewer", Object: "document:1", CorrelationId: id}
	}
	return checks
}

func TestSendBatchChecks_CountsTheChecksTheAPIAnswered(t *testing.T) {
	testCases := []struct {
		name         string
		ids          []string
		maxBatchSize int32
		answered     int
		failed       bool
	}{
		{name: "every request answered", ids: []string{"ok-1", "ok-2", "ok-3"}, maxBatchSize: 2, answered: 3},
		{name: "an HTTP error is an answer", ids: []string{"api-error-1", "ok-2", "ok-3"}, maxBatchSize: 2, answered: 3, failed: true},
		{name: "a request that isn't sent isn't counted", ids: []string{"ok-1", "unsent-2", "unsent-3"}, maxBatchSize: 1, answered: 1, failed: true},
		{name: "nothing sent", ids: []string{"unsent-1", "unsent-2"}, maxBatchSize: 1, failed: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := newSendOutcomeClient(t)
			options := &BatchCheckOptions{MaxBatchSize: fgaSdk.ToPtr(tc.maxBatchSize)}

			results, answered, err := client.sendBatchChecks(context.Background(), "01YCP46JKYM8FJCQ37NMBYHE5X", nil, checksWithIds(tc.ids...), options)

			assert.Equal(t, tc.answered, answered)
			if !tc.failed {
				require.NoError(t, err)
				assert.Len(t, results, len(tc.ids))
				return
			}
			assert.Error(t, err)
			assert.Nil(t, results)
			if strings.HasPrefix(tc.ids[0], "api-error") {
				var validation fgaSdk.FgaApiValidationError
				assert.ErrorAs(t, err, &validation)
			}
		})
	}
}

func TestSendBatchChecks_CountsNothingForACancelledContext(t *testing.T) {
	client := newSendOutcomeClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, answered, err := client.sendBatchChecks(ctx, "01YCP46JKYM8FJCQ37NMBYHE5X", nil, checksWithIds("ok-1"), &BatchCheckOptions{})

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 0, answered)
}

// scriptedTransport answers the attempts of a request in order, one function per attempt.
type scriptedTransport struct {
	mu       sync.Mutex
	attempts []func(*http.Request) (*http.Response, error)
	sent     int
}

func (s *scriptedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	s.mu.Lock()
	attempt := s.attempts[s.sent]
	s.sent++
	s.mu.Unlock()
	return attempt(request)
}

func respondWith(status int, body string, header http.Header) func(*http.Request) (*http.Response, error) {
	return func(request *http.Request) (*http.Response, error) {
		if header == nil {
			header = http.Header{}
		}
		header.Set("Content-Type", "application/json")
		return &http.Response{
			StatusCode: status,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    request,
		}, nil
	}
}

func failInTransit(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection reset by peer")
}

func TestSendBatchChecks_CountsByTheLastAttempt(t *testing.T) {
	const answer = `{"result":{"ok-1":{"allowed":true},"ok-2":{"allowed":false}}}`
	const internalError = `{"code":"internal_error","message":"internal error"}`

	testCases := []struct {
		name     string
		attempts func(cancel context.CancelFunc) []func(*http.Request) (*http.Response, error)
		answered int
		err      func(t *testing.T, err error)
	}{
		{
			name: "answered on the first attempt",
			attempts: func(context.CancelFunc) []func(*http.Request) (*http.Response, error) {
				return []func(*http.Request) (*http.Response, error){respondWith(http.StatusOK, answer, nil)}
			},
			answered: 2,
		},
		{
			name: "answered on the retry",
			attempts: func(context.CancelFunc) []func(*http.Request) (*http.Response, error) {
				return []func(*http.Request) (*http.Response, error){
					respondWith(http.StatusInternalServerError, internalError, nil),
					respondWith(http.StatusOK, answer, nil),
				}
			},
			answered: 2,
		},
		{
			name: "no response on any attempt",
			attempts: func(context.CancelFunc) []func(*http.Request) (*http.Response, error) {
				return []func(*http.Request) (*http.Response, error){failInTransit, failInTransit}
			},
			err: func(t *testing.T, err error) { assert.ErrorContains(t, err, "connection reset by peer") },
		},
		{
			name: "a 500, then a network error on the retry",
			attempts: func(context.CancelFunc) []func(*http.Request) (*http.Response, error) {
				return []func(*http.Request) (*http.Response, error){
					respondWith(http.StatusInternalServerError, internalError, nil),
					failInTransit,
				}
			},
			err: func(t *testing.T, err error) { assert.ErrorContains(t, err, "connection reset by peer") },
		},
		{
			name: "a 500, then the context is cancelled before the retry",
			attempts: func(cancel context.CancelFunc) []func(*http.Request) (*http.Response, error) {
				respond := respondWith(http.StatusInternalServerError, internalError, http.Header{"Retry-After": {"60"}})
				return []func(*http.Request) (*http.Response, error){
					func(request *http.Request) (*http.Response, error) {
						cancel()
						return respond(request)
					},
				}
			},
			answered: 2,
			err:      func(t *testing.T, err error) { assert.ErrorIs(t, err, context.Canceled) },
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			transport := &scriptedTransport{attempts: tc.attempts(cancel)}
			client, err := NewSdkClient(&ClientConfiguration{
				ApiUrl:      "http://fga.example",
				StoreId:     "01YCP46JKYM8FJCQ37NMBYHE5X",
				HTTPClient:  &http.Client{Transport: transport},
				RetryParams: &fgaSdk.RetryParams{MaxRetry: 1, MinWaitInMs: 1},
			})
			require.NoError(t, err)

			results, answered, err := client.sendBatchChecks(ctx, "01YCP46JKYM8FJCQ37NMBYHE5X", nil, checksWithIds("ok-1", "ok-2"), &BatchCheckOptions{})

			assert.Equal(t, tc.answered, answered)
			assert.Equal(t, len(transport.attempts), transport.sent, "every scripted attempt is sent")
			if tc.err == nil {
				require.NoError(t, err)
				assert.Len(t, results, 2)
				return
			}
			tc.err(t, err)
			assert.Nil(t, results)
		})
	}
}
