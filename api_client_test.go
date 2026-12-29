package openfga

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jarcoal/httpmock"
	"github.com/openfga/go-sdk/credentials"
	"github.com/openfga/go-sdk/internal/constants"
	"github.com/openfga/go-sdk/internal/tokenfailure"
	"github.com/openfga/go-sdk/oauth2"
	"github.com/openfga/go-sdk/telemetry"
)

type countingRoundTripper struct {
	base  http.RoundTripper
	count *int32
}

func (c *countingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	atomic.AddInt32(c.count, 1)
	return c.base.RoundTrip(req)
}

// Not parallel: uses httptest servers whose Close() reads the global
// http.DefaultTransport, which the httpmock-based parallel tests mutate.
func TestClientCredentialsEndToEndWithCustomClient(t *testing.T) {
	tokenRequests := int32(0)
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&tokenRequests, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"e2e-token","token_type":"Bearer","expires_in":3600}`))
	}))
	defer issuer.Close()

	var gotAuthHeader atomic.Value
	gotAuthHeader.Store("")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthHeader.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"authorization_models":[]}`))
	}))
	defer api.Close()

	var transportHits int32
	customHTTPClient := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &countingRoundTripper{base: http.DefaultTransport, count: &transportHits},
	}

	configuration, err := NewConfiguration(Configuration{
		ApiUrl: api.URL,
		Credentials: &credentials.Credentials{
			Method: credentials.CredentialsMethodClientCredentials,
			Config: &credentials.Config{
				ClientCredentialsClientId:       "client-id",
				ClientCredentialsClientSecret:   "client-secret",
				ClientCredentialsApiTokenIssuer: issuer.URL,
				ClientCredentialsApiAudience:    "https://api.example.com",
			},
		},
		HTTPClient: customHTTPClient,
	})
	if err != nil {
		t.Fatalf("Failed to create configuration: %v", err)
	}

	apiClient := NewAPIClient(configuration)

	_, _, err = apiClient.OpenFgaApi.ReadAuthorizationModels(context.Background(), "01GXSB9YR785C4FYS3C0RTG7B2").Execute()
	if err != nil {
		t.Fatalf("Request failed: %v", err)
	}

	if got := gotAuthHeader.Load().(string); got != "Bearer e2e-token" {
		t.Errorf("API request did not carry the bearer token. Got: %q", got)
	}
	if atomic.LoadInt32(&tokenRequests) == 0 {
		t.Error("Token issuer was never called")
	}
	// The custom transport must be traversed by both the API call and the
	// token fetch, since baseClient is injected via oauth2.HTTPClient.
	if atomic.LoadInt32(&transportHits) == 0 {
		t.Error("Custom transport was not used for the API request")
	}
}

// Not parallel, for the same reason as TestClientCredentialsEndToEndWithCustomClient.
func TestAPIExecutorTokenErrors(t *testing.T) {
	issuerDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	issuerDownURL := issuerDown.URL
	issuerDown.Close()

	tests := []struct {
		name       string
		issuerURL  func(t *testing.T) string
		wantStatus int
	}{
		{name: "issuer returns 429", issuerURL: issuerWithStatus(http.StatusTooManyRequests), wantStatus: http.StatusTooManyRequests},
		{name: "issuer returns 500", issuerURL: issuerWithStatus(http.StatusInternalServerError), wantStatus: http.StatusInternalServerError},
		{name: "issuer returns 401", issuerURL: issuerWithStatus(http.StatusUnauthorized), wantStatus: http.StatusUnauthorized},
		{name: "issuer unreachable", issuerURL: func(t *testing.T) string { return issuerDownURL }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var apiCalls atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				apiCalls.Add(1)
			}))
			defer api.Close()

			configuration, err := NewConfiguration(Configuration{
				ApiUrl: api.URL,
				Credentials: &credentials.Credentials{
					Method: credentials.CredentialsMethodClientCredentials,
					Config: &credentials.Config{
						ClientCredentialsClientId:       "client-id",
						ClientCredentialsClientSecret:   "client-secret",
						ClientCredentialsApiTokenIssuer: tc.issuerURL(t),
					},
				},
				HTTPClient:  &http.Client{Transport: &http.Transport{}},
				RetryParams: &RetryParams{MaxRetry: 0, MinWaitInMs: 1},
			})
			if err != nil {
				t.Fatalf("Failed to create configuration: %v", err)
			}

			request := NewAPIExecutorRequestBuilder("ReadAuthorizationModel", http.MethodGet, "/stores/{store_id}/authorization-models/{id}").
				WithPathParameter("store_id", "01GXSB9YR785C4FYS3C0RTG7B2").
				WithPathParameter("id", "01GXSA8YR785C4FYS3C0RTG7B1").
				Build()
			_, err = NewAPIClient(configuration).GetAPIExecutor().Execute(context.Background(), request)

			if apiCalls.Load() != 0 {
				t.Errorf("API was called %d times without a token; want 0", apiCalls.Load())
			}
			var tokenErr *oauth2.TokenError
			if !errors.As(err, &tokenErr) {
				t.Fatalf("errors.As(%v, *oauth2.TokenError) = false; want true", err)
			}
			if errors.As(err, &FgaApiRateLimitExceededError{}) || errors.As(err, &FgaApiInternalError{}) || errors.As(err, &FgaApiAuthenticationError{}) {
				t.Errorf("a token failure looks like an API error: %v", err)
			}
			var retrieveErr *oauth2.RetrieveError
			if tc.wantStatus == 0 {
				if errors.As(err, &retrieveErr) {
					t.Errorf("errors.As(err, *oauth2.RetrieveError) = true for a network error; want false")
				}
				return
			}
			if !errors.As(err, &retrieveErr) {
				t.Fatalf("errors.As(%v, *oauth2.RetrieveError) = false; want true", err)
			}
			if retrieveErr.Response.StatusCode != tc.wantStatus {
				t.Errorf("StatusCode = %d; want %d", retrieveErr.Response.StatusCode, tc.wantStatus)
			}
		})
	}
}

// Not parallel, for the same reason as TestClientCredentialsEndToEndWithCustomClient.
func TestAPIExecutorMarksATokenFailureAndDoesNotRetryIt(t *testing.T) {
	// The first token fetch fails: it tries two auth styles, and both get a 400, which isn't
	// retried. The executor doesn't retry it either, so the token the issuer has next isn't asked for.
	var tokenRequests, apiCalls atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tokenRequests.Add(1) <= 2 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"token","token_type":"Bearer","expires_in":3600}`))
	}))
	defer issuer.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
	}))
	defer api.Close()

	executor := newClientCredentialsExecutor(t, issuer.URL, api.URL, 0, 2)
	request := NewAPIExecutorRequestBuilder("ReadAuthorizationModel", http.MethodGet, "/stores/{store_id}/authorization-models/{id}").
		WithPathParameter("store_id", "01GXSB9YR785C4FYS3C0RTG7B2").
		WithPathParameter("id", "01GXSA8YR785C4FYS3C0RTG7B1").
		Build()
	ctx, marker := tokenfailure.WithMarker(context.Background())
	_, err := executor.Execute(ctx, request)

	var tokenErr *oauth2.TokenError
	if !errors.As(err, &tokenErr) {
		t.Fatalf("errors.As(%v, *oauth2.TokenError) = false; want true", err)
	}
	if tokenRequests.Load() != 2 || apiCalls.Load() != 0 {
		t.Errorf("token requests = %d, API calls = %d; want 2 and 0", tokenRequests.Load(), apiCalls.Load())
	}
	if !marker.Marked() {
		t.Errorf("Marked() = false after a token failure; want true")
	}
}

// Not parallel, for the same reason as TestClientCredentialsEndToEndWithCustomClient.
func TestAPIExecutorDoesNotRetryAFailedTokenRequest(t *testing.T) {
	const maxRetry = 2
	// The token client tries two auth styles, each up to MaxRetry + 1 times.
	const retriedByTheTokenClient = 2 * (maxRetry + 1)
	tests := []struct {
		name              string
		issuer            http.HandlerFunc
		wantTokenRequests int32
	}{
		{name: "issuer returns 503", issuer: answerWithStatus(http.StatusServiceUnavailable), wantTokenRequests: retriedByTheTokenClient},
		{name: "issuer returns 429", issuer: answerWithStatus(http.StatusTooManyRequests), wantTokenRequests: retriedByTheTokenClient},
		// The token client doesn't retry a 401, so it sends one request per auth style.
		{name: "issuer returns 401", issuer: answerWithStatus(http.StatusUnauthorized), wantTokenRequests: 2},
		{name: "issuer closes the connection", issuer: closeTheConnection, wantTokenRequests: retriedByTheTokenClient},
	}

	for _, tc := range tests {
		for _, send := range executorSends {
			t.Run(tc.name+"/"+send.name, func(t *testing.T) {
				var tokenRequests, apiCalls atomic.Int32
				issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					tokenRequests.Add(1)
					tc.issuer(w, r)
				}))
				defer issuer.Close()
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					apiCalls.Add(1)
				}))
				defer api.Close()

				err := send.fn(newClientCredentialsExecutor(t, issuer.URL, api.URL, 0, maxRetry))

				var tokenErr *oauth2.TokenError
				if !errors.As(err, &tokenErr) {
					t.Fatalf("errors.As(%v, *oauth2.TokenError) = false; want true", err)
				}
				if got := tokenRequests.Load(); got != tc.wantTokenRequests {
					t.Errorf("token requests = %d; want %d", got, tc.wantTokenRequests)
				}
				if got := apiCalls.Load(); got != 0 {
					t.Errorf("API calls = %d; want 0", got)
				}
			})
		}
	}
}

// Not parallel, for the same reason as TestClientCredentialsEndToEndWithCustomClient.
func TestAPIExecutorDoesNotRetryATokenRequestThatTimedOut(t *testing.T) {
	const maxRetry = 1
	release := make(chan struct{})
	var tokenRequests, apiCalls atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenRequests.Add(1)
		// Doesn't answer until the test ends, so every token request times out.
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer issuer.Close()
	defer close(release)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
	}))
	defer api.Close()

	err := executorSends[0].fn(newClientCredentialsExecutor(t, issuer.URL, api.URL, 100*time.Millisecond, maxRetry))

	// http.Client's Timeout hides the TokenError, but its error matches context.DeadlineExceeded,
	// which the executor doesn't retry.
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("errors.Is(%v, context.DeadlineExceeded) = false; want true", err)
	}
	if tokenRequests.Load() != 2*(maxRetry+1) || apiCalls.Load() != 0 {
		t.Errorf("token requests = %d, API calls = %d; want %d and 0", tokenRequests.Load(), apiCalls.Load(), 2*(maxRetry+1))
	}
}

// Not parallel, for the same reason as TestClientCredentialsEndToEndWithCustomClient.
func TestAPIExecutorStillRetriesAPIErrorsWithClientCredentials(t *testing.T) {
	const maxRetry = 2
	tests := []struct {
		name string
		api  http.HandlerFunc
	}{
		{name: "API returns 500", api: answerWithStatus(http.StatusInternalServerError)},
		{name: "API returns 429", api: answerWithStatus(http.StatusTooManyRequests)},
		{name: "API closes the connection", api: closeTheConnection},
	}

	for _, tc := range tests {
		for _, send := range executorSends {
			t.Run(tc.name+"/"+send.name, func(t *testing.T) {
				var tokenRequests, apiCalls atomic.Int32
				issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					tokenRequests.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"token","token_type":"Bearer","expires_in":3600}`))
				}))
				defer issuer.Close()
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					apiCalls.Add(1)
					tc.api(w, r)
				}))
				defer api.Close()

				err := send.fn(newClientCredentialsExecutor(t, issuer.URL, api.URL, 0, maxRetry))

				var tokenErr *oauth2.TokenError
				if err == nil || errors.As(err, &tokenErr) {
					t.Fatalf("err = %v; want an API error", err)
				}
				if tokenRequests.Load() != 1 || apiCalls.Load() != maxRetry+1 {
					t.Errorf("token requests = %d, API calls = %d; want 1 and %d", tokenRequests.Load(), apiCalls.Load(), maxRetry+1)
				}
			})
		}
	}
}

// executorSends sends one request through each of the executor's retry loops.
var executorSends = []struct {
	name string
	fn   func(executor APIExecutor) error
}{
	{name: "Execute", fn: func(executor APIExecutor) error {
		request := NewAPIExecutorRequestBuilder("ReadAuthorizationModel", http.MethodGet, "/stores/{store_id}/authorization-models/{id}").
			WithPathParameter("store_id", "01GXSB9YR785C4FYS3C0RTG7B2").
			WithPathParameter("id", "01GXSA8YR785C4FYS3C0RTG7B1").
			Build()
		_, err := executor.Execute(context.Background(), request)
		return err
	}},
	{name: "ExecuteStreaming", fn: func(executor APIExecutor) error {
		request := NewAPIExecutorRequestBuilder("StreamedListObjects", http.MethodPost, "/stores/{store_id}/streamed-list-objects").
			WithPathParameter("store_id", "01GXSB9YR785C4FYS3C0RTG7B2").
			WithBody(map[string]string{"type": "document"}).
			Build()
		channel, err := executor.ExecuteStreaming(context.Background(), request, 0)
		if channel != nil {
			channel.Close()
		}
		return err
	}},
}

// newClientCredentialsExecutor returns an executor that gets its access tokens from issuerURL.
func newClientCredentialsExecutor(t *testing.T, issuerURL, apiURL string, timeout time.Duration, maxRetry int) APIExecutor {
	t.Helper()
	configuration, err := NewConfiguration(Configuration{
		ApiUrl: apiURL,
		Credentials: &credentials.Credentials{
			Method: credentials.CredentialsMethodClientCredentials,
			Config: &credentials.Config{
				ClientCredentialsClientId:     "client-id",
				ClientCredentialsClientSecret: "client-secret",
				// A token URL of its own, so no other test's cached auth style applies.
				ClientCredentialsApiTokenIssuer: issuerURL + "/" + url.PathEscape(t.Name()),
			},
		},
		HTTPClient:  &http.Client{Timeout: timeout, Transport: &http.Transport{}},
		RetryParams: &RetryParams{MaxRetry: maxRetry, MinWaitInMs: 1},
	})
	if err != nil {
		t.Fatalf("Failed to create configuration: %v", err)
	}
	return NewAPIClient(configuration).GetAPIExecutor()
}

func answerWithStatus(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"code":"error","message":"error"}`))
	}
}

// closeTheConnection closes the connection without answering, like a network error.
func closeTheConnection(w http.ResponseWriter, r *http.Request) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

// Not parallel, for the same reason as TestClientCredentialsEndToEndWithCustomClient.
func TestAPIExecutorRequestRetryParamsKeepTheTokenRequestsRetries(t *testing.T) {
	// The token request's first attempt gets a 500, which the token request retries.
	var tokenRequests atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tokenRequests.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"token","token_type":"Bearer","expires_in":3600}`))
	}))
	defer issuer.Close()
	var apiCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer api.Close()

	configuration, err := NewConfiguration(Configuration{
		ApiUrl: api.URL,
		Credentials: &credentials.Credentials{
			Method: credentials.CredentialsMethodClientCredentials,
			Config: &credentials.Config{
				ClientCredentialsClientId:       "client-id",
				ClientCredentialsClientSecret:   "client-secret",
				ClientCredentialsApiTokenIssuer: issuer.URL,
			},
		},
		HTTPClient:  &http.Client{Transport: &http.Transport{}},
		RetryParams: &RetryParams{MaxRetry: 1, MinWaitInMs: 1},
	})
	if err != nil {
		t.Fatalf("Failed to create configuration: %v", err)
	}

	request := NewAPIExecutorRequestBuilder("ReadAuthorizationModel", http.MethodGet, "/stores/{store_id}/authorization-models/{id}").
		WithPathParameter("store_id", "01GXSB9YR785C4FYS3C0RTG7B2").
		WithPathParameter("id", "01GXSA8YR785C4FYS3C0RTG7B1").
		WithRetryParams(&RetryParams{MaxRetry: 0}).
		Build()
	_, err = NewAPIClient(configuration).GetAPIExecutor().Execute(context.Background(), request)

	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if tokenRequests.Load() != 2 || apiCalls.Load() != 1 {
		t.Errorf("token requests = %d, API calls = %d; want 2 and 1", tokenRequests.Load(), apiCalls.Load())
	}
}

func issuerWithStatus(status int) func(t *testing.T) string {
	return func(t *testing.T) string {
		issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
		}))
		t.Cleanup(issuer.Close)
		return issuer.URL
	}
}

func TestDumpRequestRedacted(t *testing.T) {
	t.Parallel()

	const requestBody = `{"name":"store"}`
	request, err := http.NewRequest(http.MethodPost, "https://api.example.com/stores", strings.NewReader(requestBody))
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer secret-api-token")
	request.Header.Set("Proxy-Authorization", "Basic c2VjcmV0LXByb3h5")
	request.Header.Set("Cookie", "session=secret-cookie; theme=dark")
	request.Header.Set("Content-Type", "application/json")

	dump, err := dumpRequestRedacted(request)
	if err != nil {
		t.Fatalf("dumpRequestRedacted failed: %v", err)
	}

	output := string(dump)
	for _, secret := range []string{"secret-api-token", "c2VjcmV0LXByb3h5", "secret-cookie"} {
		if strings.Contains(output, secret) {
			t.Errorf("Dump contains %q:\n%s", secret, output)
		}
	}
	for _, want := range []string{
		"Authorization: Bearer [REDACTED]",
		"Proxy-Authorization: Basic [REDACTED]",
		"Cookie: [REDACTED]",
		"Content-Type: application/json",
		requestBody,
	} {
		if !strings.Contains(output, want) {
			t.Errorf("Dump is missing %q:\n%s", want, output)
		}
	}

	if got := request.Header.Get("Authorization"); got != "Bearer secret-api-token" {
		t.Errorf("Request header was modified. Got: %q", got)
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		t.Fatalf("Failed to read request body: %v", err)
	}
	if string(body) != requestBody {
		t.Errorf("Request body was not preserved. Got: %q", string(body))
	}
}

// Not parallel: captures the output of the standard logger, and uses an
// httptest server (see TestClientCredentialsEndToEndWithCustomClient).
func TestDebugOutputDoesNotContainApiToken(t *testing.T) {
	var gotAuthHeader, gotBody atomic.Value
	gotAuthHeader.Store("")
	gotBody.Store("")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthHeader.Store(r.Header.Get("Authorization"))
		body, _ := io.ReadAll(r.Body)
		gotBody.Store(string(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	defer api.Close()

	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)

	configuration, err := NewConfiguration(Configuration{
		ApiUrl: api.URL,
		Credentials: &credentials.Credentials{
			Method: credentials.CredentialsMethodApiToken,
			Config: &credentials.Config{
				ApiToken: "test-api-token",
			},
		},
		Debug: true,
	})
	if err != nil {
		t.Fatalf("Failed to create configuration: %v", err)
	}

	apiClient := NewAPIClient(configuration)

	requestBody := CheckRequest{
		TupleKey: CheckRequestTupleKey{
			User:     "user:anne",
			Relation: "viewer",
			Object:   "document:roadmap",
		},
	}
	_, _, err = apiClient.OpenFgaApi.Check(context.Background(), "01GXSB9YR785C4FYS3C0RTG7B2").Body(requestBody).Execute()
	if err != nil {
		t.Fatalf("Request failed: %v", err)
	}

	output := logs.String()
	if strings.Contains(output, "test-api-token") {
		t.Errorf("Debug output contains the API token:\n%s", output)
	}
	if !strings.Contains(output, "Authorization: Bearer [REDACTED]") {
		t.Errorf("Debug output does not contain the redacted Authorization header:\n%s", output)
	}
	if got := gotAuthHeader.Load().(string); got != "Bearer test-api-token" {
		t.Errorf("API request did not carry the API token. Got: %q", got)
	}
	if got := gotBody.Load().(string); !strings.Contains(got, `"user:anne"`) {
		t.Errorf("API request body was not sent. Got: %q", got)
	}
}

func TestApiClientCreatedWithDefaultTelemetry(t *testing.T) {
	cfg := Configuration{
		HTTPClient: &http.Client{Timeout: 10 * time.Second},
		ApiUrl:     "http://localhost:8080/",
	}
	_ = NewAPIClient(&cfg)

	telemetry1 := telemetry.Get(telemetry.TelemetryFactoryParameters{Configuration: cfg.Telemetry})
	telemetry2 := telemetry.Get(telemetry.TelemetryFactoryParameters{Configuration: cfg.Telemetry})

	if telemetry1 != telemetry2 {
		t.Fatalf("Telemetry instance should be the same")
	}
}

func TestApiClientWithCredentials(t *testing.T) {
	t.Run("ApiToken credentials should be applied with custom HTTPClient", func(t *testing.T) {
		// Not parallel: httpmock mutates the custom client's transport.
		customHTTPClient := &http.Client{
			Timeout: 30 * time.Second,
		}

		configuration, err := NewConfiguration(Configuration{
			ApiHost: "api." + constants.SampleBaseDomain,
			Credentials: &credentials.Credentials{
				Method: credentials.CredentialsMethodApiToken,
				Config: &credentials.Config{
					ApiToken: "test-api-token",
				},
			},
			HTTPClient: customHTTPClient,
		})
		if err != nil {
			t.Fatalf("Failed to create configuration: %v", err)
		}

		apiClient := NewAPIClient(configuration)

		httpmock.ActivateNonDefault(customHTTPClient)
		defer httpmock.DeactivateAndReset()

		authHeaderReceived := false
		expectedAuthHeader := "Bearer test-api-token"

		httpmock.RegisterResponder("GET", fmt.Sprintf("%s/stores/%s/authorization-models", configuration.ApiUrl, "01GXSB9YR785C4FYS3C0RTG7B2"),
			func(req *http.Request) (*http.Response, error) {
				authHeader := req.Header.Get("Authorization")
				if authHeader == expectedAuthHeader {
					authHeaderReceived = true
				}

				resp, err := httpmock.NewJsonResponse(200, ReadAuthorizationModelsResponse{
					AuthorizationModels: []AuthorizationModel{
						{
							Id:              "01GXSA8YR785C4FYS3C0RTG7B1",
							TypeDefinitions: []TypeDefinition{},
						},
					},
				})
				if err != nil {
					return httpmock.NewStringResponse(500, ""), nil
				}
				return resp, nil
			},
		)

		_, _, err = apiClient.OpenFgaApi.ReadAuthorizationModels(context.Background(), "01GXSB9YR785C4FYS3C0RTG7B2").Execute()
		if err != nil {
			t.Fatalf("Request failed: %v", err)
		}

		if !authHeaderReceived {
			t.Errorf("Authorization header was not sent when custom HTTPClient was provided")
		}

		// Verify that the custom HTTPClient is preserved (not replaced)
		if apiClient.GetConfig().HTTPClient != customHTTPClient {
			t.Error("Custom HTTPClient was replaced when it should have been preserved for ApiToken")
		}
	})

	t.Run("ClientCredentials should wrap custom HTTPClient", func(t *testing.T) {
		t.Parallel()
		customHTTPClient := &http.Client{
			Timeout: 30 * time.Second,
		}

		configuration, err := NewConfiguration(Configuration{
			ApiHost: "api." + constants.SampleBaseDomain,
			Credentials: &credentials.Credentials{
				Method: credentials.CredentialsMethodClientCredentials,
				Config: &credentials.Config{
					ClientCredentialsClientId:       "test-client-id",
					ClientCredentialsClientSecret:   "test-client-secret",
					ClientCredentialsApiTokenIssuer: "https://issuer.example.com",
					ClientCredentialsApiAudience:    "https://api.example.com",
				},
			},
			HTTPClient: customHTTPClient,
		})
		if err != nil {
			t.Fatalf("Failed to create configuration: %v", err)
		}

		apiClient := NewAPIClient(configuration)

		// The HTTPClient should be replaced with an OAuth2-enabled client
		if configuration.HTTPClient == customHTTPClient {
			t.Error("HTTPClient was not replaced with OAuth2-enabled client when ClientCredentials were provided")
		}

		// The OAuth2 client should not be nil or default
		if configuration.HTTPClient == nil || configuration.HTTPClient == http.DefaultClient {
			t.Error("OAuth2 client should not be nil or default client")
		}

		// Verify the client was created successfully
		if apiClient == nil {
			t.Error("APIClient should not be nil")
		}

		oauthTransport, ok := configuration.HTTPClient.Transport.(*oauth2.Transport)
		if !ok {
			t.Fatalf("HTTPClient.Transport should be an *oauth2.Transport, got: %T", configuration.HTTPClient.Transport)
		}
		// customHTTPClient.Transport is nil here, so OAuth2 falls back to http.DefaultTransport.
		if oauthTransport.Base != nil && oauthTransport.Base != http.DefaultTransport {
			t.Errorf("OAuth2 transport Base should be nil or http.DefaultTransport, got: %T", oauthTransport.Base)
		}
	})

	t.Run("Credentials should work when HTTPClient is nil", func(t *testing.T) {
		// Not parallel: httpmock.Activate() swaps the global http.DefaultTransport.
		configuration, err := NewConfiguration(Configuration{
			ApiHost: "api." + constants.SampleBaseDomain,
			Credentials: &credentials.Credentials{
				Method: credentials.CredentialsMethodApiToken,
				Config: &credentials.Config{
					ApiToken: "test-api-token",
				},
			},
		})
		if err != nil {
			t.Fatalf("Failed to create configuration: %v", err)
		}

		apiClient := NewAPIClient(configuration)

		httpmock.Activate()
		defer httpmock.DeactivateAndReset()

		authHeaderReceived := false
		expectedAuthHeader := "Bearer test-api-token"

		httpmock.RegisterResponder("GET", fmt.Sprintf("%s/stores/%s/authorization-models", configuration.ApiUrl, "01GXSB9YR785C4FYS3C0RTG7B2"),
			func(req *http.Request) (*http.Response, error) {
				authHeader := req.Header.Get("Authorization")
				if authHeader == expectedAuthHeader {
					authHeaderReceived = true
				}

				resp, err := httpmock.NewJsonResponse(200, ReadAuthorizationModelsResponse{
					AuthorizationModels: []AuthorizationModel{
						{
							Id:              "01GXSA8YR785C4FYS3C0RTG7B1",
							TypeDefinitions: []TypeDefinition{},
						},
					},
				})
				if err != nil {
					return httpmock.NewStringResponse(500, ""), nil
				}
				return resp, nil
			},
		)

		_, _, err = apiClient.OpenFgaApi.ReadAuthorizationModels(context.Background(), "01GXSB9YR785C4FYS3C0RTG7B2").Execute()
		if err != nil {
			t.Fatalf("Request failed: %v", err)
		}

		if !authHeaderReceived {
			t.Errorf("Authorization header was not sent")
		}
	})

	t.Run("ApiToken with custom transport and authentication", func(t *testing.T) {
		t.Parallel()
		customClient := &http.Client{
			Timeout: 45 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 10,
				IdleConnTimeout:     90 * time.Second,
			},
		}

		configuration, err := NewConfiguration(Configuration{
			ApiUrl: "https://api." + constants.SampleBaseDomain,
			Credentials: &credentials.Credentials{
				Method: credentials.CredentialsMethodApiToken,
				Config: &credentials.Config{
					ApiToken: "production-token",
				},
			},
			HTTPClient: customClient,
		})
		if err != nil {
			t.Fatalf("Failed to create configuration: %v", err)
		}

		apiClient := NewAPIClient(configuration)

		authHeader, exists := apiClient.GetConfig().DefaultHeaders["Authorization"]
		if !exists || authHeader != "Bearer production-token" {
			t.Error("Authorization header not properly set with custom HTTPClient")
		}

		// Verify that the custom HTTPClient with custom Transport is preserved
		if apiClient.GetConfig().HTTPClient != customClient {
			t.Error("Custom HTTPClient was not preserved")
		}
	})

	t.Run("ClientCredentials with custom transport settings wraps correctly", func(t *testing.T) {
		t.Parallel()
		// This test validates the fix for issue #234:
		// Custom HTTPClient should be wrapped by OAuth2 client, not replaced
		customTransport := &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     90 * time.Second,
		}

		customTimeout := 30 * time.Second
		customHTTPClient := &http.Client{
			Timeout:   customTimeout,
			Transport: customTransport,
		}

		configuration, err := NewConfiguration(Configuration{
			ApiHost: "api." + constants.SampleBaseDomain,
			Credentials: &credentials.Credentials{
				Method: credentials.CredentialsMethodClientCredentials,
				Config: &credentials.Config{
					ClientCredentialsClientId:       "test-client-id",
					ClientCredentialsClientSecret:   "test-client-secret",
					ClientCredentialsApiTokenIssuer: "https://issuer.example.com/token",
					ClientCredentialsApiAudience:    "https://api.example.com",
				},
			},
			HTTPClient: customHTTPClient,
		})
		if err != nil {
			t.Fatalf("Failed to create configuration: %v", err)
		}

		apiClient := NewAPIClient(configuration)

		// The HTTPClient should be replaced with OAuth2-enabled client
		if configuration.HTTPClient == customHTTPClient {
			t.Error("HTTPClient was not replaced with OAuth2-enabled client when ClientCredentials were provided")
		}

		// The OAuth2 client should not be nil or default
		if configuration.HTTPClient == nil || configuration.HTTPClient == http.DefaultClient {
			t.Error("OAuth2 client should not be nil or default client")
		}

		// Verify the client was created successfully without warnings
		if apiClient == nil {
			t.Error("APIClient should not be nil")
		}

		// The key validation: OAuth2 client wraps the custom client
		// This means both credentials AND custom transport settings work together
		if apiClient.GetConfig().HTTPClient == customHTTPClient {
			t.Error("HTTPClient should be the OAuth2 wrapper, not the original custom client")
		}

		// Verify that the OAuth2 transport actually wraps the customTransport
		finalClient := apiClient.GetConfig().HTTPClient
		if finalClient.Transport != nil {
			oauthTransport, ok := finalClient.Transport.(*oauth2.Transport)
			if !ok {
				t.Errorf("HTTPClient.Transport should be an *oauth2.Transport, got: %T", finalClient.Transport)
			} else {
				// Verify that the Base transport matches the customTransport
				if oauthTransport.Base != customTransport {
					t.Errorf("OAuth2 transport Base does not match customTransport. Expected: %p, Got: %p", customTransport, oauthTransport.Base)
				}
			}
		} else {
			t.Error("HTTPClient.Transport should not be nil")
		}

		if finalClient.Timeout != customTimeout {
			t.Errorf("Custom HTTPClient Timeout was not preserved. Expected: %v, Got: %v", customTimeout, finalClient.Timeout)
		}

		if customHTTPClient.Transport != customTransport {
			t.Error("Original custom HTTPClient.Transport was mutated; it should be left untouched")
		}
	})

	t.Run("Custom HTTPClient preserved when no credentials provided", func(t *testing.T) {
		t.Parallel()
		customHTTPClient := &http.Client{
			Timeout: 20 * time.Second,
		}

		configuration, err := NewConfiguration(Configuration{
			ApiHost:    "api." + constants.SampleBaseDomain,
			HTTPClient: customHTTPClient,
		})
		if err != nil {
			t.Fatalf("Failed to create configuration: %v", err)
		}

		_ = NewAPIClient(configuration)

		// With no credentials, custom client should be preserved as-is
		if configuration.HTTPClient != customHTTPClient {
			t.Error("Custom HTTPClient should be preserved when no credentials provided")
		}
	})
}

func TestHandleAPIErrorKeepsTheModelDecodeError(t *testing.T) {
	const storeID = "01GXSB9YR785C4FYS3C0RTG7B2"

	client := NewAPIClient(&Configuration{ApiUrl: constants.TestApiUrl})
	req, err := http.NewRequest(http.MethodPost, constants.TestApiUrl+"/stores/"+storeID+"/check", nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError} {
		resp := &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Request: req}

		err := client.handleAPIError(resp, []byte("not json"), nil, "Check", storeID)

		var apiErr interface{ ModelDecodeError() error }
		if !errors.As(err, &apiErr) {
			t.Fatalf("status %d: got %T, want an error with ModelDecodeError", status, err)
		}
		if decodeErr := apiErr.ModelDecodeError(); decodeErr == nil || !strings.Contains(decodeErr.Error(), "invalid character") {
			t.Errorf("status %d: ModelDecodeError() = %v, want the JSON decode error", status, decodeErr)
		}
	}
}
