// Copyright 2014 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package internal

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openfga/go-sdk/internal/utils/retryutils"
)

const (
	testMaxRetry    = 2
	testMinWaitInMs = 20
	testURL         = "https://auth.fga.example"
)

var testTokenRequestConfig = RequestConfig{
	RetryParams: retryutils.RetryParams{
		MaxRetry:    testMaxRetry,
		MinWaitInMs: testMinWaitInMs,
	},
	Debug: false,
}

func TestRetrieveToken_InParams(t *testing.T) {
	ResetAuthCache()
	const clientID = "client-id"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.FormValue("client_id"), clientID; got != want {
			t.Errorf("client_id = %q; want %q", got, want)
		}
		if got, want := r.FormValue("client_secret"), ""; got != want {
			t.Errorf("client_secret = %q; want empty", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token": "ACCESS_TOKEN", "token_type": "bearer"}`)
	}))
	defer ts.Close()
	_, err := RetrieveToken(context.Background(), clientID, "", ts.URL, url.Values{}, AuthStyleInParams, RequestConfig{
		RetryParams: retryutils.RetryParams{
			MaxRetry:    1,
			MinWaitInMs: testMinWaitInMs,
		},
	})
	if err != nil {
		t.Errorf("RetrieveToken = %v; want no error", err)
	}
}

func TestRetrieveTokenWithContexts(t *testing.T) {
	ResetAuthCache()
	const clientID = "client-id"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token": "ACCESS_TOKEN", "token_type": "bearer"}`)
	}))
	defer ts.Close()

	_, err := RetrieveToken(context.Background(), clientID, "", ts.URL, url.Values{}, AuthStyleInParams, testTokenRequestConfig)
	if err != nil {
		t.Errorf("RetrieveToken (with background context) = %v; want no error", err)
	}

	retrieved := make(chan struct{})
	cancellingts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-retrieved
	}))
	defer cancellingts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = RetrieveToken(ctx, clientID, "", cancellingts.URL, url.Values{}, AuthStyleInParams, testTokenRequestConfig)
	close(retrieved)
	if err == nil {
		t.Errorf("RetrieveToken (with cancelled context) = nil; want error")
	}
}

// Test the retry logic where request is successful at the end
func TestRetrieveTokenWithContextsRetry(t *testing.T) {
	ResetAuthCache()
	const clientID = "client-id"

	type JSONResponse struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	expectedResponse := JSONResponse{
		AccessToken: "ACCESS_TOKEN",
		TokenType:   "bearer",
	}

	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	firstMock := httpmock.NewStringResponder(429, "")
	secondMock, _ := httpmock.NewJsonResponder(200, expectedResponse)

	httpmock.RegisterResponder("POST", testURL,
		firstMock.Then(firstMock).Then(firstMock).Then(secondMock),
	)

	_, err := RetrieveToken(context.Background(), clientID, "", testURL, url.Values{}, AuthStyleInParams, RequestConfig{
		RetryParams: retryutils.RetryParams{
			MaxRetry:    3,
			MinWaitInMs: testMinWaitInMs,
		},
	})
	if err != nil {
		t.Errorf("RetrieveToken (with background context) = %v; want no error", err)
	}
}

// Test the retry logic where request is successful at the end
func TestRetrieveTokenWithContextsRetryMaxExceeded(t *testing.T) {
	ResetAuthCache()
	const clientID = "client-id"

	type JSONResponse struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	expectedResponse := JSONResponse{
		AccessToken: "ACCESS_TOKEN",
		TokenType:   "bearer",
	}

	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	firstMock := httpmock.NewStringResponder(429, "")
	secondMock, _ := httpmock.NewJsonResponder(200, expectedResponse)

	httpmock.RegisterResponder("POST", testURL,
		firstMock.Then(firstMock).Then(firstMock).Then(secondMock),
	)

	_, err := RetrieveToken(context.Background(), clientID, "", testURL, url.Values{}, AuthStyleInParams, RequestConfig{
		RetryParams: retryutils.RetryParams{
			MaxRetry:    2,
			MinWaitInMs: testMinWaitInMs,
		},
	})
	if err == nil {
		t.Errorf("RetrieveToken (with background context); expected error after exceeding max retries, got none")
	}
}

func TestRetrieveTokenWithContextsFailure(t *testing.T) {
	ResetAuthCache()
	const clientID = "client-id"

	type JSONResponse struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}

	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	firstMock := httpmock.NewStringResponder(429, "")

	httpmock.RegisterResponder("POST", testURL,
		firstMock,
	)

	_, err := RetrieveToken(context.Background(), clientID, "", testURL, url.Values{}, AuthStyleInParams, testTokenRequestConfig)
	if err == nil {
		t.Errorf("Expect error to be returned when oauth server fails consistently")
	}
}

// Test that a 401 returns an error straight away
func TestRetrieveTokenWithUnauthorizedErrors(t *testing.T) {
	ResetAuthCache()
	const clientID = "client-id"

	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	firstMock := httpmock.NewStringResponder(401, "")

	httpmock.RegisterResponder("POST", testURL,
		firstMock,
	)

	// Set AuthStyleInParams to avoid making a discovery request
	_, err := RetrieveToken(context.Background(), clientID, "", testURL, url.Values{}, AuthStyleInParams, testTokenRequestConfig)
	if err == nil {
		t.Errorf("Expect error to be returned when oauth server fails consistently")
	}

	if httpmock.GetTotalCallCount() != 1 {
		t.Errorf("Expected request to be called once and not be retried on a 401, it was called %v times", httpmock.GetTotalCallCount())
	}
}

// Test that a 500 retries
func TestRetrieveTokenWithServerErrorRetries(t *testing.T) {
	ResetAuthCache()
	const clientID = "client-id"

	type JSONResponse struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	expectedResponse := JSONResponse{
		AccessToken: "ACCESS_TOKEN",
		TokenType:   "bearer",
	}

	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	firstMock := httpmock.NewStringResponder(500, "")
	secondMock, _ := httpmock.NewJsonResponder(200, expectedResponse)

	httpmock.RegisterResponder("POST", testURL,
		firstMock.Then(firstMock).Then(secondMock),
	)

	// Set AuthStyleInParams to avoid making a discovery request
	_, err := RetrieveToken(context.Background(), clientID, "", testURL, url.Values{}, AuthStyleInParams, testTokenRequestConfig)
	if err != nil {
		t.Errorf("RetrieveToken (with background context) = %v; want no error", err)
	}
}

// Test that constant 500s errors
func TestRetrieveTokenWithServerErrorEventuallyErrors(t *testing.T) {
	ResetAuthCache()
	const clientID = "client-id"

	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	firstMock := httpmock.NewStringResponder(500, "")

	httpmock.RegisterResponder("POST", testURL,
		firstMock,
	)

	// Set AuthStyleInParams to avoid making a discovery request
	_, err := RetrieveToken(context.Background(), clientID, "", testURL, url.Values{}, AuthStyleInParams, testTokenRequestConfig)
	if err == nil {
		t.Errorf("Expect error to be returned when oauth server fails consistently")
	}

	// Expect the request to be called once and then retried testMaxRetry times
	if httpmock.GetTotalCallCount() != testMaxRetry+1 {
		t.Errorf("Expected request to be retried %v times on a 500, it was retried %v", testMaxRetry, httpmock.GetTotalCallCount()-1)
	}
}

func TestExpiresInUpperBound(t *testing.T) {
	var e expirationTime
	if err := e.UnmarshalJSON([]byte(fmt.Sprint(int64(math.MaxInt32) + 1))); err != nil {
		t.Fatal(err)
	}
	const want = math.MaxInt32
	if e != want {
		t.Errorf("expiration time = %v; want %v", e, want)
	}
}

// Test that a canceled context interrupts the wait between token retries.
func TestRetrieveTokenWithContextsCancelDuringRetryWait(t *testing.T) {
	ResetAuthCache()
	const clientID = "client-id"

	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	var requests atomic.Int32
	httpmock.RegisterResponder(http.MethodPost, testURL, func(req *http.Request) (*http.Response, error) {
		requests.Add(1)
		resp := httpmock.NewStringResponse(http.StatusTooManyRequests, "")
		resp.Header.Set("Retry-After", "60")
		return resp, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := RetrieveToken(ctx, clientID, "", testURL, url.Values{}, AuthStyleInParams, RequestConfig{
			RetryParams: retryutils.RetryParams{
				MaxRetry:    testMaxRetry,
				MinWaitInMs: testMinWaitInMs,
			},
		})
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, int32(1), requests.Load(), "token endpoint should be called once")
	case <-time.After(5 * time.Second):
		t.Fatal("RetrieveToken did not return after the context deadline; the retry wait ignored the context")
	}
}

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

func TestRetrieveToken_CancellationStopsAuthStyleFallback(t *testing.T) {
	t.Parallel()

	const (
		clientID = "client-id"
		tokenURL = testURL + "/cancelled-auth-style-probe"
	)

	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	transport := httpmock.NewMockTransport()
	transport.RegisterResponder(http.MethodPost, tokenURL, func(req *http.Request) (*http.Response, error) {
		resp := httpmock.NewStringResponse(http.StatusTooManyRequests, "")
		resp.Header.Set("Retry-After", "60")
		resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancel}
		return resp, nil
	})
	ctx := context.WithValue(baseCtx, HTTPClient, &http.Client{Transport: transport})

	done := make(chan error, 1)
	go func() {
		_, err := RetrieveToken(ctx, clientID, "", tokenURL, url.Values{}, AuthStyleUnknown, RequestConfig{
			RetryParams: retryutils.RetryParams{
				MaxRetry:    testMaxRetry,
				MinWaitInMs: testMinWaitInMs,
			},
		})
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, transport.GetTotalCallCount(), "auth-style fallback should not run after cancellation")
	case <-time.After(5 * time.Second):
		t.Fatal("RetrieveToken did not return after cancellation; the retry wait ignored the context")
	}
}

func TestRetrieveErrorDoesNotRetainCredentials(t *testing.T) {
	ResetAuthCache()
	const clientSecret = "very-secret-client-secret"

	t.Run("AuthStyleInHeader strips the Authorization header", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NotEmpty(t, r.Header.Get("Authorization"), "token request should be authenticated")
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer ts.Close()

		_, err := RetrieveToken(context.Background(), "client-id", clientSecret, ts.URL, url.Values{}, AuthStyleInHeader, testTokenRequestConfig)
		require.Error(t, err)

		var rErr *RetrieveError
		require.ErrorAs(t, err, &rErr)
		require.NotNil(t, rErr.Response)
		assert.Equal(t, http.StatusUnauthorized, rErr.Response.StatusCode)
		require.NotNil(t, rErr.Response.Request)
		assert.Empty(t, rErr.Response.Request.Header.Get("Authorization"))
		assert.Nil(t, rErr.Response.Request.Body)
		assert.Nil(t, rErr.Response.Request.GetBody)
	})

	t.Run("AuthStyleInParams strips the request body", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			require.Contains(t, string(body), "client_secret", "token request should carry the secret")
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer ts.Close()

		_, err := RetrieveToken(context.Background(), "client-id", clientSecret, ts.URL, url.Values{}, AuthStyleInParams, testTokenRequestConfig)
		require.Error(t, err)

		var rErr *RetrieveError
		require.ErrorAs(t, err, &rErr)
		require.NotNil(t, rErr.Response)
		require.NotNil(t, rErr.Response.Request)
		assert.Nil(t, rErr.Response.Request.Body)
		assert.Nil(t, rErr.Response.Request.GetBody)
	})

	t.Run("retried requests stay authenticated", func(t *testing.T) {
		var authenticated atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				authenticated.Add(1)
			}
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer ts.Close()

		_, err := RetrieveToken(context.Background(), "client-id", clientSecret, ts.URL, url.Values{}, AuthStyleInHeader, testTokenRequestConfig)
		require.Error(t, err)
		assert.Equal(t, int32(testMaxRetry+1), authenticated.Load(), "every attempt should carry the Authorization header")
	})
}

func TestRetrieveTokenRetriesSendRequestBody(t *testing.T) {
	const (
		errorBody = `{"error":"temporarily_unavailable"}`
		tokenBody = `{"access_token":"ACCESS_TOKEN","token_type":"bearer"}`
	)
	attempts := testMaxRetry + 1
	unavailable := make([]int, attempts)
	recovers := make([]int, attempts)
	for i := range unavailable {
		unavailable[i] = http.StatusServiceUnavailable
		recovers[i] = http.StatusInternalServerError
	}
	recovers[attempts-1] = http.StatusOK

	tests := []struct {
		name       string
		statuses   []int
		wantToken  string
		wantStatus int
		wantBody   string
	}{
		{
			name:      "succeeds when a later attempt is accepted",
			statuses:  recovers,
			wantToken: "ACCESS_TOKEN",
		},
		{
			name:       "returns the endpoint failure when every attempt is unavailable",
			statuses:   unavailable,
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   errorBody,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ResetAuthCache()

			var mu sync.Mutex
			var bodies []string
			var readErr error

			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				mu.Lock()
				if err != nil && readErr == nil {
					readErr = err
				} else if err == nil && r.ContentLength >= 0 && int64(len(body)) != r.ContentLength && readErr == nil {
					readErr = fmt.Errorf("body length %d, Content-Length %d", len(body), r.ContentLength)
				}
				n := len(bodies)
				bodies = append(bodies, string(body))
				mu.Unlock()
				if err != nil {
					http.Error(w, "read body", http.StatusBadRequest)
					return
				}
				if n >= len(tt.statuses) {
					http.Error(w, "unexpected attempt", http.StatusBadRequest)
					return
				}
				status := tt.statuses[n]
				w.Header().Set("Content-Type", "application/json")
				if status == http.StatusOK {
					_, _ = w.Write([]byte(tokenBody))
					return
				}
				w.WriteHeader(status)
				if status == http.StatusServiceUnavailable {
					_, _ = w.Write([]byte(errorBody))
				}
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()

			ctx := context.WithValue(context.Background(), HTTPClient, srv.Client())
			token, err := RetrieveToken(ctx, "client-id", "client-secret", srv.URL,
				url.Values{"audience": {"api"}}, AuthStyleInParams, testTokenRequestConfig)

			mu.Lock()
			gotBodies := append([]string(nil), bodies...)
			gotReadErr := readErr
			mu.Unlock()
			require.NoError(t, gotReadErr)
			require.Len(t, gotBodies, len(tt.statuses))
			for i, body := range gotBodies {
				require.NotEmpty(t, body, "attempt %d sent an empty body", i)
				require.Equal(t, gotBodies[0], body, "attempt %d sent a different body", i)
			}

			if tt.wantToken != "" {
				require.NoError(t, err)
				require.Equal(t, tt.wantToken, token.AccessToken)
				return
			}

			var rErr *RetrieveError
			require.ErrorAs(t, err, &rErr)
			require.NotNil(t, rErr.Response)
			assert.Equal(t, tt.wantStatus, rErr.Response.StatusCode)
			assert.Equal(t, tt.wantBody, string(rErr.Body))
		})
	}
}
