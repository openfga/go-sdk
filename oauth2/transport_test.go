package oauth2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openfga/go-sdk/internal/tokenfailure"
)

type tokenSource struct{ token *Token }

func (t *tokenSource) Token() (*Token, error) {
	return t.token, nil
}

func TestTransportNilTokenSource(t *testing.T) {
	tr := &Transport{}
	server := newMockServer(func(w http.ResponseWriter, r *http.Request) {})
	defer server.Close()
	client := &http.Client{Transport: tr}
	resp, err := client.Get(server.URL)
	if err == nil {
		t.Errorf("got no errors, want an error with nil token source")
	}
	if resp != nil {
		t.Errorf("Response = %v; want nil", resp)
	}
}

type readCloseCounter struct {
	CloseCount int
	ReadErr    error
}

func (r *readCloseCounter) Read(b []byte) (int, error) {
	return 0, r.ReadErr
}

func (r *readCloseCounter) Close() error {
	r.CloseCount++
	return nil
}

func TestTransportCloseRequestBody(t *testing.T) {
	tr := &Transport{}
	server := newMockServer(func(w http.ResponseWriter, r *http.Request) {})
	defer server.Close()
	client := &http.Client{Transport: tr}
	body := &readCloseCounter{
		ReadErr: errors.New("readCloseCounter.Read not implemented"),
	}
	resp, err := client.Post(server.URL, "application/json", body)
	if err == nil {
		t.Errorf("got no errors, want an error with nil token source")
	}
	if resp != nil {
		t.Errorf("Response = %v; want nil", resp)
	}
	if expected := 1; body.CloseCount != expected {
		t.Errorf("Body was closed %d times, expected %d", body.CloseCount, expected)
	}
}

func TestTransportCloseRequestBodySuccess(t *testing.T) {
	tr := &Transport{
		Source: StaticTokenSource(&Token{
			AccessToken: "abc",
		}),
	}
	server := newMockServer(func(w http.ResponseWriter, r *http.Request) {})
	defer server.Close()
	client := &http.Client{Transport: tr}
	body := &readCloseCounter{
		ReadErr: io.EOF,
	}
	resp, err := client.Post(server.URL, "application/json", body)
	if err != nil {
		t.Errorf("got error %v; expected none", err)
	}
	if resp == nil {
		t.Errorf("Response is nil; expected non-nil")
	}
	if expected := 1; body.CloseCount != expected {
		t.Errorf("Body was closed %d times, expected %d", body.CloseCount, expected)
	}
}

func TestTransportTokenSource(t *testing.T) {
	ts := &tokenSource{
		token: &Token{
			AccessToken: "abc",
		},
	}
	tr := &Transport{
		Source: ts,
	}
	server := newMockServer(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Header.Get("Authorization"), "Bearer abc"; got != want {
			t.Errorf("Authorization header = %q; want %q", got, want)
		}
	})
	defer server.Close()
	client := &http.Client{Transport: tr}
	res, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
}

// Test for case-sensitive token types, per https://github.com/golang/oauth2/issues/113
func TestTransportTokenSourceTypes(t *testing.T) {
	const val = "abc"
	tests := []struct {
		key  string
		val  string
		want string
	}{
		{key: "bearer", val: val, want: "Bearer abc"},
		{key: "mac", val: val, want: "MAC abc"},
		{key: "basic", val: val, want: "Basic abc"},
	}
	for _, tc := range tests {
		ts := &tokenSource{
			token: &Token{
				AccessToken: tc.val,
				TokenType:   tc.key,
			},
		}
		tr := &Transport{
			Source: ts,
		}
		server := newMockServer(func(w http.ResponseWriter, r *http.Request) {
			if got, want := r.Header.Get("Authorization"), tc.want; got != want {
				t.Errorf("Authorization header (%q) = %q; want %q", val, got, want)
			}
		})
		defer server.Close()
		client := &http.Client{Transport: tr}
		res, err := client.Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
}

type errorTokenSource struct{ err error }

func (s *errorTokenSource) Token() (*Token, error) {
	return nil, s.err
}

func TestTransportTokenError(t *testing.T) {
	retrieveErr := &RetrieveError{
		Response: &http.Response{Status: "429 Too Many Requests", StatusCode: http.StatusTooManyRequests},
		Body:     []byte("slow down"),
	}
	tests := []struct {
		name string
		err  error
	}{
		{name: "retrieve error", err: retrieveErr},
		{name: "other error", err: errors.New("dial tcp: connection refused")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var sent atomic.Bool
			server := newMockServer(func(w http.ResponseWriter, r *http.Request) { sent.Store(true) })
			defer server.Close()
			client := &http.Client{Transport: &Transport{Source: &errorTokenSource{err: tc.err}}}

			res, err := client.Get(server.URL)
			if res != nil {
				_ = res.Body.Close()
				t.Fatalf("Response = %v; want nil", res)
			}
			if sent.Load() {
				t.Errorf("request was sent without a token")
			}

			var tokenErr *TokenError
			if !errors.As(err, &tokenErr) {
				t.Fatalf("errors.As(%T, *TokenError) = false; want true", err)
			}
			if tokenErr.Err != tc.err {
				t.Errorf("TokenError.Err = %v; want %v", tokenErr.Err, tc.err)
			}
			if !errors.Is(err, tc.err) {
				t.Errorf("errors.Is(err, source error) = false; want true")
			}
			// The message is the same as before the source error was wrapped.
			want := (&url.Error{Op: "Get", URL: server.URL, Err: tc.err}).Error()
			if got := err.Error(); got != want {
				t.Errorf("err.Error() = %q; want %q", got, want)
			}
		})
	}
}

// fakeNetError is a net.Error with a chosen Timeout and Temporary.
type fakeNetError struct{ timeout, temporary bool }

func (e fakeNetError) Error() string   { return "fake network error" }
func (e fakeNetError) Timeout() bool   { return e.timeout }
func (e fakeNetError) Temporary() bool { return e.temporary }

// TestTokenErrorUsesTheFirstErrorWithTheMethod pins errors.As semantics: in a joined error, the
// first error with a Timeout or Temporary method decides, even if a later one would say true.
func TestTokenErrorUsesTheFirstErrorWithTheMethod(t *testing.T) {
	t.Parallel()
	no, yes := fakeNetError{}, fakeNetError{timeout: true, temporary: true}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "not a timeout first", err: errors.Join(no, yes), want: false},
		{name: "a timeout first", err: errors.Join(yes, no), want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tokenErr := &TokenError{Err: tc.err}
			if got := tokenErr.Timeout(); got != tc.want {
				t.Errorf("Timeout() = %v; want %v", got, tc.want)
			}
			if got := tokenErr.Temporary(); got != tc.want {
				t.Errorf("Temporary() = %v; want %v", got, tc.want)
			}
		})
	}
}

func TestTokenErrorTimeoutAndTemporary(t *testing.T) {
	tests := []struct {
		name          string
		err           error
		wantTimeout   bool
		wantTemporary bool
	}{
		{name: "timeout", err: fakeNetError{timeout: true, temporary: true}, wantTimeout: true, wantTemporary: true},
		{name: "wrapped timeout", err: fmt.Errorf("oauth2: %w", fakeNetError{timeout: true}), wantTimeout: true},
		{name: "not a timeout", err: fakeNetError{temporary: true}, wantTemporary: true},
		{name: "plain error", err: errors.New("no token")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tokenErr := &TokenError{Err: tc.err}
			if got := tokenErr.Timeout(); got != tc.wantTimeout {
				t.Errorf("Timeout() = %v; want %v", got, tc.wantTimeout)
			}
			if got := tokenErr.Temporary(); got != tc.wantTemporary {
				t.Errorf("Temporary() = %v; want %v", got, tc.wantTemporary)
			}

			// The same answer through http.Client.Do, which wraps it in a *url.Error.
			server := newMockServer(func(w http.ResponseWriter, r *http.Request) {})
			defer server.Close()
			client := &http.Client{Transport: &Transport{Source: &errorTokenSource{err: tc.err}}}
			res, err := client.Get(server.URL)
			if res != nil {
				_ = res.Body.Close()
			}
			var urlErr *url.Error
			if !errors.As(err, &urlErr) {
				t.Fatalf("errors.As(%v, *url.Error) = false; want true", err)
			}
			if got := urlErr.Timeout(); got != tc.wantTimeout {
				t.Errorf("(*url.Error).Timeout() = %v; want %v", got, tc.wantTimeout)
			}
			if got := os.IsTimeout(err); got != tc.wantTimeout {
				t.Errorf("os.IsTimeout = %v; want %v", got, tc.wantTimeout)
			}
		})
	}
}

func TestTransportTokenErrorKeepsRetrieveError(t *testing.T) {
	source := &RetrieveError{
		Response: &http.Response{Status: "500 Internal Server Error", StatusCode: http.StatusInternalServerError},
	}
	server := newMockServer(func(w http.ResponseWriter, r *http.Request) {})
	defer server.Close()
	client := &http.Client{Transport: &Transport{Source: &errorTokenSource{err: source}}}

	res, err := client.Get(server.URL)
	if res != nil {
		_ = res.Body.Close()
	}

	var retrieveErr *RetrieveError
	if !errors.As(err, &retrieveErr) {
		t.Fatalf("errors.As(%T, *RetrieveError) = false; want true", err)
	}
	if retrieveErr.Response.StatusCode != http.StatusInternalServerError {
		t.Errorf("StatusCode = %d; want %d", retrieveErr.Response.StatusCode, http.StatusInternalServerError)
	}
}

func TestTransportMarksTokenFailuresOnTheRequestContext(t *testing.T) {
	tests := []struct {
		name       string
		source     TokenSource
		wantMarked bool
	}{
		{name: "token failure", source: &errorTokenSource{err: errors.New("no token")}, wantMarked: true},
		{name: "token", source: StaticTokenSource(&Token{AccessToken: "abc"})},
		{name: "nil source", source: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := newMockServer(func(w http.ResponseWriter, r *http.Request) {})
			defer server.Close()
			client := &http.Client{Transport: &Transport{Source: tc.source}}

			ctx, marker := tokenfailure.WithMarker(context.Background())
			_, other := tokenfailure.WithMarker(context.Background())
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			res, _ := client.Do(req)
			if res != nil {
				_ = res.Body.Close()
			}

			if got := marker.Marked(); got != tc.wantMarked {
				t.Errorf("Marked() = %v; want %v", got, tc.wantMarked)
			}
			if other.Marked() {
				t.Errorf("a marker the request didn't use was marked")
			}
		})
	}
}

// flakyTokenSource fails its first Token call, then returns a token.
type flakyTokenSource struct{ calls atomic.Int32 }

func (s *flakyTokenSource) Token() (*Token, error) {
	if s.calls.Add(1) == 1 {
		return nil, errors.New("no token")
	}
	return &Token{AccessToken: "abc"}, nil
}

func TestTransportClearsTheMarkWhenARetryGetsAToken(t *testing.T) {
	server := newMockServer(func(w http.ResponseWriter, r *http.Request) {})
	defer server.Close()
	client := &http.Client{Transport: &Transport{Source: &flakyTokenSource{}}}
	ctx, marker := tokenfailure.WithMarker(context.Background())

	for attempt, wantMarked := range []bool{true, false} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, _ := client.Do(req)
		if res != nil {
			_ = res.Body.Close()
		}
		if got := marker.Marked(); got != wantMarked {
			t.Errorf("attempt %d: Marked() = %v; want %v", attempt+1, got, wantMarked)
		}
	}
}

func TestTransportNilTokenSourceIsNotTokenError(t *testing.T) {
	server := newMockServer(func(w http.ResponseWriter, r *http.Request) {})
	defer server.Close()
	client := &http.Client{Transport: &Transport{}}

	res, err := client.Get(server.URL)
	if res != nil {
		_ = res.Body.Close()
	}

	var tokenErr *TokenError
	if errors.As(err, &tokenErr) {
		t.Errorf("errors.As(err, *TokenError) = true for a nil Source; want false")
	}
}

func TestTokenValidNoAccessToken(t *testing.T) {
	token := &Token{}
	if token.Valid() {
		t.Errorf("got valid with no access token; want invalid")
	}
}

func TestExpiredWithExpiry(t *testing.T) {
	token := &Token{
		Expiry: time.Now().Add(-5 * time.Hour),
	}
	if token.Valid() {
		t.Errorf("got valid with expired token; want invalid")
	}
}

func newMockServer(handler func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(handler))
}
