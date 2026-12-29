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
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/jarcoal/httpmock"
	"github.com/openfga/go-sdk/credentials"
	"github.com/openfga/go-sdk/internal/constants"
	"github.com/openfga/go-sdk/oauth2"
	"github.com/openfga/go-sdk/telemetry"
	"github.com/stretchr/testify/require"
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

func TestApiClientsDoNotGrowTheTelemetryRegistry(t *testing.T) {
	t.Parallel()

	transport := httpmock.NewMockTransport()
	transport.RegisterResponder(http.MethodGet, constants.TestApiUrl+"/stores",
		httpmock.NewStringResponder(http.StatusOK, `{"stores":[],"continuation_token":""}`).HeaderSet(http.Header{"Content-Type": {"application/json"}}))

	var released []weak.Pointer[telemetry.Configuration]
	for range 20 {
		cfg := Configuration{
			HTTPClient: &http.Client{Timeout: 10 * time.Second, Transport: transport},
			ApiUrl:     constants.TestApiUrl,
		}
		client := NewAPIClient(&cfg)

		_, _, err := client.OpenFgaApi.ListStores(context.Background()).Execute()
		require.NoError(t, err, "ListStores failed")
		released = append(released, weak.Make(cfg.Telemetry))
	}

	// A goroutine from a finished request can hold it briefly, so give the GC a few tries.
	require.Eventually(t, func() bool {
		runtime.GC()
		for _, p := range released {
			if p.Value() != nil {
				return false
			}
		}
		return true
	}, time.Second, 10*time.Millisecond, "a dropped client's telemetry is still reachable")
}

func TestApiClientsDoNotChangeSharedCredentials(t *testing.T) {
	t.Parallel()

	sharedCredentials := &credentials.Credentials{
		Method: credentials.CredentialsMethodApiToken,
		Config: &credentials.Config{ApiToken: "some-token"},
	}

	for range 3 {
		cfg := Configuration{
			ApiUrl:         "http://localhost:8080",
			HTTPClient:     &http.Client{},
			Credentials:    sharedCredentials,
			DefaultHeaders: map[string]string{},
		}
		_ = NewAPIClient(&cfg)
	}

	// The clients bind their telemetry to their own copy of the credentials, so the shared
	// credentials don't keep any of them reachable.
	require.Nil(t, sharedCredentials.Context, "the shared credentials' context was changed")
}

type sentinelTransport struct{}

func (sentinelTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("not used")
}

func TestApiClientsReusingConfigurationDoNotStackOAuthClients(t *testing.T) {
	t.Parallel()

	base := sentinelTransport{}
	cfg := Configuration{
		ApiUrl:     "http://localhost:8080",
		HTTPClient: &http.Client{Transport: base},
		Credentials: &credentials.Credentials{
			Method: credentials.CredentialsMethodClientCredentials,
			Config: &credentials.Config{
				ClientCredentialsClientId:       "id",
				ClientCredentialsClientSecret:   "secret",
				ClientCredentialsApiTokenIssuer: "http://localhost:8080/oauth/token",
			},
		},
		DefaultHeaders: map[string]string{},
	}

	for range 3 {
		_ = NewAPIClient(&cfg)
	}

	authTransport, ok := cfg.HTTPClient.Transport.(*oauth2.Transport)
	require.True(t, ok, "expected an OAuth transport, got %T", cfg.HTTPClient.Transport)
	require.Equal(t, base, authTransport.Base, "the OAuth transport wraps %T instead of the original transport", authTransport.Base)
}

func TestApiClientUsesReplacedTelemetryConfiguration(t *testing.T) {
	t.Parallel()

	client := NewAPIClient(&Configuration{ApiUrl: "http://localhost:8080"})

	replaced := &telemetry.Configuration{Metrics: &telemetry.MetricsConfiguration{}}
	client.GetConfig().Telemetry = replaced

	m, ok := client.metrics().(*telemetry.Metrics)
	require.True(t, ok, "unexpected metrics type %T", client.metrics())
	require.Same(t, replaced.Metrics, m.Configuration, "metrics still use the telemetry configuration from construction time")
}

func TestApiClientsReusingConfigurationKeepHTTPClientSettings(t *testing.T) {
	t.Parallel()

	base := sentinelTransport{}
	cfg := Configuration{
		ApiUrl:     "http://localhost:8080",
		HTTPClient: &http.Client{Transport: base},
		Credentials: &credentials.Credentials{
			Method: credentials.CredentialsMethodClientCredentials,
			Config: &credentials.Config{
				ClientCredentialsClientId:       "id",
				ClientCredentialsClientSecret:   "secret",
				ClientCredentialsApiTokenIssuer: "http://localhost:8080/oauth/token",
			},
		},
		DefaultHeaders: map[string]string{},
	}

	_ = NewAPIClient(&cfg)
	cfg.HTTPClient.Timeout = 2 * time.Second
	_ = NewAPIClient(&cfg)

	require.Equal(t, 2*time.Second, cfg.HTTPClient.Timeout, "the timeout set after the first client was lost")
	authTransport, ok := cfg.HTTPClient.Transport.(*oauth2.Transport)
	require.True(t, ok, "expected an OAuth transport, got %T", cfg.HTTPClient.Transport)
	require.Equal(t, base, authTransport.Base, "the OAuth transport wraps %T instead of the original transport", authTransport.Base)
}

func TestApiClientUsesDefaultTelemetryWhenConfigurationIsRemoved(t *testing.T) {
	t.Parallel()

	client := NewAPIClient(&Configuration{
		ApiUrl:    "http://localhost:8080",
		Telemetry: &telemetry.Configuration{Metrics: &telemetry.MetricsConfiguration{}},
	})
	client.GetConfig().Telemetry = nil

	m, ok := client.metrics().(*telemetry.Metrics)
	require.True(t, ok, "unexpected metrics type %T", client.metrics())
	require.NotNil(t, m.Configuration, "metrics still use the empty configuration after it was removed")
	require.NotNil(t, m.Configuration.METRIC_HISTOGRAM_REQUEST_DURATION, "metrics still use the empty configuration after it was removed")
	require.Same(t, m, client.metrics(), "a new telemetry instance was created on every call")
}

func TestApiClientCopiesShareTelemetry(t *testing.T) {
	t.Parallel()

	client := NewAPIClient(&Configuration{ApiUrl: "http://localhost:8080"})
	clientCopy := *client

	require.Same(t, client.metrics(), clientCopy.metrics(), "a copy of the client doesn't use the client's telemetry")
}
