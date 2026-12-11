// Copyright 2014 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package clientcredentials

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openfga/go-sdk/internal/tokenfailure"
	"github.com/openfga/go-sdk/oauth2"
	"github.com/openfga/go-sdk/oauth2/internal"
)

func newConf(serverURL string) *Config {
	return &Config{
		ClientID:       "CLIENT_ID",
		ClientSecret:   "CLIENT_SECRET",
		Scopes:         []string{"scope1", "scope2"},
		TokenURL:       serverURL + "/token",
		EndpointParams: url.Values{"audience": {"audience1"}},
	}
}

type mockTransport struct {
	rt func(req *http.Request) (resp *http.Response, err error)
}

func (t *mockTransport) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	return t.rt(req)
}

func TestTokenSourceGrantTypeOverride(t *testing.T) {
	wantGrantType := "password"
	var gotGrantType string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("io.ReadAll(r.Body) == %v, %v, want _, <nil>", body, err)
		}
		if err := r.Body.Close(); err != nil {
			t.Errorf("r.Body.Close() == %v, want <nil>", err)
		}
		values, err := url.ParseQuery(string(body))
		if err != nil {
			t.Errorf("url.ParseQuery(%q) == %v, %v, want _, <nil>", body, values, err)
		}
		gotGrantType = values.Get("grant_type")
		w.Header().Set("Content-Type", "application/x-www-form-urlencoded")
		_, _ = w.Write([]byte("access_token=90d64460d14870c08c81352a05dedd3465940a7c&token_type=bearer"))
	}))
	config := &Config{
		ClientID:     "CLIENT_ID",
		ClientSecret: "CLIENT_SECRET",
		Scopes:       []string{"scope"},
		TokenURL:     ts.URL + "/token",
		EndpointParams: url.Values{
			"grant_type": {wantGrantType},
		},
	}
	token, err := config.TokenSource(context.Background()).Token()
	if err != nil {
		t.Errorf("config.TokenSource(_).Token() == %v, %v, want !<nil>, <nil>", token, err)
	}
	if gotGrantType != wantGrantType {
		t.Errorf("grant_type == %q, want %q", gotGrantType, wantGrantType)
	}
}

func TestTokenRequest(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() != "/token" {
			t.Errorf("authenticate client request URL = %q; want %q", r.URL, "/token")
		}
		headerAuth := r.Header.Get("Authorization")
		if headerAuth != "Basic Q0xJRU5UX0lEOkNMSUVOVF9TRUNSRVQ=" {
			t.Errorf("Unexpected authorization header, %v is found.", headerAuth)
		}
		if got, want := r.Header.Get("Content-Type"), "application/x-www-form-urlencoded"; got != want {
			t.Errorf("Content-Type header = %q; want %q", got, want)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			_ = r.Body.Close()
			t.Errorf("failed reading request body: %s", err)
			return
		}
		if err != nil {
			t.Errorf("failed reading request body: %s.", err)
		}
		if string(body) != "audience=audience1&grant_type=client_credentials&scope=scope1+scope2" {
			t.Errorf("payload = %q; want %q", string(body), "grant_type=client_credentials&scope=scope1+scope2")
		}
		w.Header().Set("Content-Type", "application/x-www-form-urlencoded")
		_, _ = w.Write([]byte("access_token=90d64460d14870c08c81352a05dedd3465940a7c&token_type=bearer"))
	}))
	defer ts.Close()
	conf := newConf(ts.URL)
	tok, err := conf.Token(context.Background())
	if err != nil {
		t.Error(err)
	}
	if !tok.Valid() {
		t.Fatalf("token invalid. got: %#v", tok)
	}
	if tok.AccessToken != "90d64460d14870c08c81352a05dedd3465940a7c" {
		t.Errorf("Access token = %q; want %q", tok.AccessToken, "90d64460d14870c08c81352a05dedd3465940a7c")
	}
	if tok.TokenType != "bearer" {
		t.Errorf("token type = %q; want %q", tok.TokenType, "bearer")
	}
}

func TestTokenRefreshRequest(t *testing.T) {
	internal.ResetAuthCache()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() == "/somethingelse" {
			return
		}
		if r.URL.String() != "/token" {
			t.Errorf("Unexpected token refresh request URL: %q", r.URL)
		}
		headerContentType := r.Header.Get("Content-Type")
		if got, want := headerContentType, "application/x-www-form-urlencoded"; got != want {
			t.Errorf("Content-Type = %q; want %q", got, want)
		}
		body, _ := io.ReadAll(r.Body)
		const want = "audience=audience1&grant_type=client_credentials&scope=scope1+scope2"
		if string(body) != want {
			t.Errorf("Unexpected refresh token payload.\n got: %s\nwant: %s\n", body, want)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token": "foo", "refresh_token": "bar"}`)
	}))
	defer ts.Close()
	conf := newConf(ts.URL)
	c := conf.Client(context.Background())
	_, _ = c.Get(ts.URL + "/somethingelse")
}

func TestClientTokenErrors(t *testing.T) {
	issuerDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	issuerDownURL := issuerDown.URL
	issuerDown.Close()

	tests := []struct {
		name       string
		issuerURL  func(t *testing.T) string
		wantStatus int
	}{
		{
			name: "issuer returns 429",
			issuerURL: func(t *testing.T) string {
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusTooManyRequests)
				}))
				t.Cleanup(ts.Close)
				return ts.URL
			},
			wantStatus: http.StatusTooManyRequests,
		},
		{
			name: "issuer returns 400",
			issuerURL: func(t *testing.T) string {
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusBadRequest)
				}))
				t.Cleanup(ts.Close)
				return ts.URL
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:      "issuer unreachable",
			issuerURL: func(t *testing.T) string { return issuerDownURL },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			internal.ResetAuthCache()
			var apiCalls atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				apiCalls.Add(1)
			}))
			defer api.Close()

			client := newConf(tc.issuerURL(t)).Client(context.Background())
			res, err := client.Get(api.URL)
			if res != nil {
				_ = res.Body.Close()
				t.Fatalf("Response = %v; want nil", res)
			}
			if apiCalls.Load() != 0 {
				t.Errorf("API was called %d times without a token; want 0", apiCalls.Load())
			}

			var tokenErr *oauth2.TokenError
			if !errors.As(err, &tokenErr) {
				t.Fatalf("errors.As(%v, *oauth2.TokenError) = false; want true", err)
			}

			var retrieveErr *oauth2.RetrieveError
			isRetrieveErr := errors.As(err, &retrieveErr)
			if tc.wantStatus == 0 {
				if isRetrieveErr {
					t.Errorf("errors.As(err, *oauth2.RetrieveError) = true for a network error; want false")
				}
				return
			}
			if !isRetrieveErr {
				t.Fatalf("errors.As(%v, *oauth2.RetrieveError) = false; want true", err)
			}
			if retrieveErr.Response.StatusCode != tc.wantStatus {
				t.Errorf("StatusCode = %d; want %d", retrieveErr.Response.StatusCode, tc.wantStatus)
			}
		})
	}
}

func TestClientTokenRequestTimeout(t *testing.T) {
	internal.ResetAuthCache()
	release := make(chan struct{})
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Doesn't answer until the test ends, so the token request times out.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer issuer.Close()
	defer close(release)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer api.Close()

	// The token request uses this client, with its timeout.
	base := &http.Client{Timeout: 20 * time.Millisecond, Transport: &http.Transport{}}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, base)
	res, err := newConf(issuer.URL).Client(ctx).Get(api.URL)
	if res != nil {
		_ = res.Body.Close()
		t.Fatalf("Response = %v; want nil", res)
	}

	var tokenErr *oauth2.TokenError
	if !errors.As(err, &tokenErr) {
		t.Fatalf("errors.As(%v, *oauth2.TokenError) = false; want true", err)
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) || !urlErr.Timeout() {
		t.Errorf("(*url.Error).Timeout() = false for %v; want true", err)
	}
	if !os.IsTimeout(err) {
		t.Errorf("os.IsTimeout(%v) = false; want true", err)
	}
}

// When the API client has a Timeout too, http.Client replaces the TokenError with an
// error that keeps only its message. The request's context still records the failure.
func TestClientTokenRequestTimeoutMarksTheRequest(t *testing.T) {
	internal.ResetAuthCache()
	release := make(chan struct{})
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer issuer.Close()
	defer close(release)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer api.Close()

	// Like the SDK's client credentials: the API client is a copy of the base client.
	base := &http.Client{Timeout: 20 * time.Millisecond, Transport: &http.Transport{}}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, base)
	client := *base
	client.Transport = &oauth2.Transport{Base: base.Transport, Source: newConf(issuer.URL).TokenSource(ctx)}

	requestCtx, marker := tokenfailure.WithMarker(context.Background())
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, api.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.Do(req)
	if res != nil {
		_ = res.Body.Close()
		t.Fatalf("Response = %v; want nil", res)
	}

	var tokenErr *oauth2.TokenError
	if errors.As(err, &tokenErr) {
		t.Logf("http.Client kept the TokenError: %v", err)
	}
	if !os.IsTimeout(err) {
		t.Errorf("os.IsTimeout(%v) = false; want true", err)
	}
	if !marker.Marked() {
		t.Errorf("Marked() = false; want true")
	}
}
