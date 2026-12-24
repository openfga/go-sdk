package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fgaSdk "github.com/openfga/go-sdk"
)

func TestFgaMergeEquivalentChecksError(t *testing.T) {
	t.Parallel()

	t.Run("without a cause", func(t *testing.T) {
		t.Parallel()
		err := FgaMergeEquivalentChecksError{error: "the authorization model response is empty"}
		assert.EqualError(t, err, "the authorization model response is empty")
		assert.NoError(t, err.Unwrap())
	})

	t.Run("with a cause", func(t *testing.T) {
		t.Parallel()
		cause := errors.New("type definition 0 has no type")
		err := error(FgaMergeEquivalentChecksError{error: "couldn't work out the authorization model's aliases", cause: cause})
		assert.EqualError(t, err, "couldn't work out the authorization model's aliases: type definition 0 has no type")
		assert.ErrorIs(t, err, cause)
	})
}

func TestFailedCallNoTokenAndNoAccess_HaveTheirErrorsMessage(t *testing.T) {
	t.Parallel()

	readErr := errors.New("403 forbidden")
	assert.EqualError(t, failedCall{err: readErr}, readErr.Error())
	assert.ErrorIs(t, failedCall{err: readErr}, readErr)
	assert.EqualError(t, noToken{err: readErr}, readErr.Error())
	assert.EqualError(t, noAccess{err: readErr, status: http.StatusForbidden}, readErr.Error())
	assert.ErrorIs(t, noAccess{err: readErr, status: http.StatusForbidden}, readErr)
	assert.Equal(t, http.StatusForbidden, responseStatusCode(noAccess{err: io.ErrUnexpectedEOF, status: http.StatusForbidden}))
}

// fgaApiErrorFor returns what the executor returns when the API answers with status and body.
func fgaApiErrorFor(t *testing.T, status int, body string) (*fgaSdk.APIExecutorResponse, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	client := newMergeTestClient(t, server.URL)
	request := fgaSdk.NewAPIExecutorRequestBuilder("ReadAuthorizationModel", http.MethodGet, "/stores/{store_id}/authorization-models/{id}").
		WithPathParameter("store_id", mergeStoreId).
		WithPathParameter("id", mergeModelId).
		Build()
	response, err := client.GetAPIExecutor().Execute(context.Background(), request)
	require.Error(t, err)
	return response, err
}

func TestIsFgaApiError(t *testing.T) {
	t.Parallel()

	// Statuses and codes like the ones the model read looks for.
	statuses := []int{http.StatusUnauthorized, http.StatusForbidden}
	codes := []string{string(fgaSdk.NOTFOUNDERRORCODE_STORE_ID_NOT_FOUND), string(fgaSdk.ERRORCODE_AUTHORIZATION_MODEL_NOT_FOUND)}
	testCases := []struct {
		name     string
		status   int    // the API's answer, or 0 to use response and err
		body     string // the API's answer
		response *fgaSdk.APIExecutorResponse
		err      error
		want     bool
	}{
		{name: "401", status: http.StatusUnauthorized, body: `{"code":"unauthenticated"}`, want: true},
		{name: "403", status: http.StatusForbidden, body: `{"code":"forbidden"}`, want: true},
		{name: "403 whose body couldn't be read", response: &fgaSdk.APIExecutorResponse{StatusCode: http.StatusForbidden}, err: io.ErrUnexpectedEOF, want: true},
		{name: "store not found", status: http.StatusNotFound, body: `{"code":"store_id_not_found","message":"no"}`, want: true},
		{name: "model not found", status: http.StatusBadRequest, body: `{"code":"authorization_model_not_found","message":"no"}`, want: true},
		{name: "other 404", status: http.StatusNotFound, body: `{"code":"undefined_endpoint","message":"no"}`},
		{name: "other 400", status: http.StatusBadRequest, body: `{"code":"validation_error","message":"no"}`},
		{name: "500", status: http.StatusInternalServerError, body: `{"code":"internal_error","message":"boom"}`},
		{name: "network error", err: errors.New("connection reset")},
		{name: "context canceled", err: context.Canceled},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			response, err := tc.response, tc.err
			if tc.status != 0 {
				response, err = fgaApiErrorFor(t, tc.status, tc.body)
			}
			assert.Equal(t, tc.want, isFgaApiError(response, err, statuses, codes))
		})
	}
}

func TestFgaApiErrorCode(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{name: "validation error", status: http.StatusBadRequest, body: `{"code":"authorization_model_not_found","message":"no"}`, want: "authorization_model_not_found"},
		{name: "not found error", status: http.StatusNotFound, body: `{"code":"store_id_not_found","message":"no"}`, want: "store_id_not_found"},
		{name: "internal error", status: http.StatusInternalServerError, body: `{"code":"internal_error","message":"boom"}`, want: "internal_error"},
		{name: "other API error", status: http.StatusConflict, body: `{"code":"conflict","message":"no"}`, want: "conflict"},
		{name: "API error without a code", status: http.StatusUnauthorized, body: `{"code":"unauthenticated"}`, want: ""},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := fgaApiErrorFor(t, tc.status, tc.body)
			assert.Equal(t, tc.want, fgaApiErrorCode(err))
			assert.Equal(t, tc.want, fgaApiErrorCode(fmt.Errorf("read: %w", err)), "wrapped")
		})
	}

	t.Run("not an API error", func(t *testing.T) {
		t.Parallel()
		assert.Empty(t, fgaApiErrorCode(errors.New("connection reset")))
	})
}

func TestResponseStatusCode(t *testing.T) {
	t.Parallel()

	_, err := fgaApiErrorFor(t, http.StatusTooManyRequests, `{"code":"rate_limit_exceeded"}`)
	assert.Equal(t, http.StatusTooManyRequests, responseStatusCode(err))
	assert.Equal(t, http.StatusTooManyRequests, responseStatusCode(fmt.Errorf("read: %w", err)))
	assert.Zero(t, responseStatusCode(errors.New("connection reset")))
}
