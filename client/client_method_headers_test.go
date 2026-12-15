package client_test

import (
	"context"
	"net/http"
	"regexp"
	"sync"
	"testing"

	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fgaSdkClient "github.com/openfga/go-sdk/client"
)

const (
	clientMethodHeader        = "X-Openfga-Client-Method"
	clientBulkRequestIdHeader = "X-Openfga-Client-Bulk-Request-Id"
)

var uuidV4Pattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// headerRecorder records the headers of each request the client sends.
type headerRecorder struct {
	mu       sync.Mutex
	requests []http.Header
}

func (r *headerRecorder) all() []http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]http.Header(nil), r.requests...)
}

// newRecordingClient returns a client whose requests all get responseBody back from
// an isolated mock transport, and the recorder that sees them.
func newRecordingClient(t *testing.T, responseBody string) (*fgaSdkClient.OpenFgaClient, *headerRecorder) {
	t.Helper()

	recorder := &headerRecorder{}
	transport := httpmock.NewMockTransport()
	transport.RegisterNoResponder(func(req *http.Request) (*http.Response, error) {
		recorder.mu.Lock()
		recorder.requests = append(recorder.requests, req.Header.Clone())
		recorder.mu.Unlock()

		resp := httpmock.NewStringResponse(http.StatusOK, responseBody)
		resp.Header.Set("Content-Type", "application/json")
		return resp, nil
	})

	client, err := fgaSdkClient.NewSdkClient(&fgaSdkClient.ClientConfiguration{
		ApiUrl:     "https://api.fga.example",
		StoreId:    "01H0H015178Y2V4CX10C2KGHF4",
		HTTPClient: &http.Client{Transport: transport},
	})
	require.NoError(t, err)

	return client, recorder
}

// assertSharedBulkRequestId checks that every request carries the same, well-formed bulk request ID and returns it.
func assertSharedBulkRequestId(t *testing.T, requests []http.Header) string {
	t.Helper()

	require.NotEmpty(t, requests)
	bulkId := requests[0].Get(clientBulkRequestIdHeader)
	assert.Regexp(t, uuidV4Pattern, bulkId)
	for _, headers := range requests {
		assert.Equal(t, bulkId, headers.Get(clientBulkRequestIdHeader))
	}
	return bulkId
}

func TestClientMethodHeaders(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	noTransaction := fgaSdkClient.ClientWriteOptions{
		Transaction: &fgaSdkClient.TransactionOptions{Disable: true, MaxPerChunk: 1},
	}
	tests := []struct {
		name     string
		response string
		call     func(*fgaSdkClient.OpenFgaClient) error
		// wantRequests is how many requests the call sends.
		wantRequests int
		// wantMethod is the client method header each request carries, empty for none.
		wantMethod string
		// wantBulkId is set when the requests share a bulk request ID, and unset when they carry none.
		wantBulkId bool
	}{
		{
			name:     "ClientBatchCheck",
			response: `{"allowed":true}`,
			call: func(c *fgaSdkClient.OpenFgaClient) error {
				_, err := c.ClientBatchCheck(ctx).Body(fgaSdkClient.ClientBatchCheckClientBody{
					{User: "user:anne", Relation: "viewer", Object: "document:1"},
					{User: "user:anne", Relation: "viewer", Object: "document:2"},
					{User: "user:anne", Relation: "viewer", Object: "document:3"},
				}).Execute()
				return err
			},
			wantRequests: 3, wantMethod: "ClientBatchCheck", wantBulkId: true,
		},
		{
			name:     "ListRelations",
			response: `{"allowed":true}`,
			call: func(c *fgaSdkClient.OpenFgaClient) error {
				_, err := c.ListRelations(ctx).Body(fgaSdkClient.ClientListRelationsRequest{
					User:      "user:anne",
					Object:    "document:1",
					Relations: []string{"viewer", "editor"},
				}).Execute()
				return err
			},
			wantRequests: 2, wantMethod: "ListRelations", wantBulkId: true,
		},
		{
			name:     "BatchCheck",
			response: `{"result":{}}`,
			call: func(c *fgaSdkClient.OpenFgaClient) error {
				batchSize := int32(1)
				_, err := c.BatchCheck(ctx).Body(fgaSdkClient.ClientBatchCheckRequest{
					Checks: []fgaSdkClient.ClientBatchCheckItem{
						{User: "user:anne", Relation: "viewer", Object: "document:1", CorrelationId: "1"},
						{User: "user:anne", Relation: "viewer", Object: "document:2", CorrelationId: "2"},
					},
				}).Options(fgaSdkClient.BatchCheckOptions{MaxBatchSize: &batchSize}).Execute()
				return err
			},
			wantRequests: 2, wantBulkId: true,
		},
		{
			name:     "WriteWithTransactionsDisabled",
			response: `{}`,
			call: func(c *fgaSdkClient.OpenFgaClient) error {
				_, err := c.Write(ctx).Body(fgaSdkClient.ClientWriteRequest{
					Writes: []fgaSdkClient.ClientTupleKey{
						{User: "user:anne", Relation: "viewer", Object: "document:1"},
						{User: "user:anne", Relation: "viewer", Object: "document:2"},
					},
				}).Options(noTransaction).Execute()
				return err
			},
			wantRequests: 2, wantMethod: "Write", wantBulkId: true,
		},
		{
			name:     "WriteInTransaction",
			response: `{}`,
			call: func(c *fgaSdkClient.OpenFgaClient) error {
				_, err := c.Write(ctx).Body(fgaSdkClient.ClientWriteRequest{
					Writes: []fgaSdkClient.ClientTupleKey{{User: "user:anne", Relation: "viewer", Object: "document:1"}},
				}).Execute()
				return err
			},
			wantRequests: 1,
		},
		{
			name:     "WriteTuples",
			response: `{}`,
			call: func(c *fgaSdkClient.OpenFgaClient) error {
				_, err := c.WriteTuples(ctx).Body(fgaSdkClient.ClientWriteTuplesBody{
					{User: "user:anne", Relation: "viewer", Object: "document:1"},
				}).Execute()
				return err
			},
			wantRequests: 1, wantMethod: "WriteTuples",
		},
		{
			name:     "DeleteTuples",
			response: `{}`,
			call: func(c *fgaSdkClient.OpenFgaClient) error {
				_, err := c.DeleteTuples(ctx).Body(fgaSdkClient.ClientDeleteTuplesBody{
					{User: "user:anne", Relation: "viewer", Object: "document:1"},
				}).Execute()
				return err
			},
			wantRequests: 1, wantMethod: "DeleteTuples",
		},
		{
			name:     "WriteTuplesWithTransactionsDisabled",
			response: `{}`,
			call: func(c *fgaSdkClient.OpenFgaClient) error {
				_, err := c.WriteTuples(ctx).Body(fgaSdkClient.ClientWriteTuplesBody{
					{User: "user:anne", Relation: "viewer", Object: "document:1"},
					{User: "user:anne", Relation: "viewer", Object: "document:2"},
				}).Options(noTransaction).Execute()
				return err
			},
			wantRequests: 2, wantMethod: "WriteTuples", wantBulkId: true,
		},
		{
			name:     "ReadLatestAuthorizationModel",
			response: `{"authorization_models":[]}`,
			call: func(c *fgaSdkClient.OpenFgaClient) error {
				_, err := c.ReadLatestAuthorizationModel(ctx).Execute()
				return err
			},
			wantRequests: 1, wantMethod: "ReadLatestAuthorizationModel",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client, recorder := newRecordingClient(t, tt.response)

			require.NoError(t, tt.call(client))

			requests := recorder.all()
			require.Len(t, requests, tt.wantRequests)
			for _, headers := range requests {
				assert.Equal(t, tt.wantMethod, headers.Get(clientMethodHeader))
			}
			if tt.wantBulkId {
				assertSharedBulkRequestId(t, requests)
			} else {
				for _, headers := range requests {
					assert.Empty(t, headers.Get(clientBulkRequestIdHeader))
				}
			}
		})
	}

	t.Run("CallerHeadersAreKept", func(t *testing.T) {
		t.Parallel()
		client, recorder := newRecordingClient(t, `{"allowed":true}`)

		// Header names are case-insensitive, so a lowercase name counts as set
		callerHeaders := map[string]string{
			"x-openfga-client-method":          "MyMethod",
			"X-OpenFGA-Client-Bulk-Request-Id": "my-bulk-id",
		}
		_, err := client.ClientBatchCheck(context.Background()).Body(fgaSdkClient.ClientBatchCheckClientBody{
			{User: "user:anne", Relation: "viewer", Object: "document:1"},
		}).Options(fgaSdkClient.ClientBatchCheckClientOptions{
			RequestOptions: fgaSdkClient.RequestOptions{Headers: callerHeaders},
		}).Execute()
		require.NoError(t, err)

		requests := recorder.all()
		require.Len(t, requests, 1)
		assert.Equal(t, "MyMethod", requests[0].Get(clientMethodHeader))
		assert.Equal(t, "my-bulk-id", requests[0].Get(clientBulkRequestIdHeader))
		assert.Len(t, callerHeaders, 2, "the caller's headers map must not be modified")
	})

	t.Run("EachCallGetsItsOwnBulkRequestId", func(t *testing.T) {
		t.Parallel()
		client, recorder := newRecordingClient(t, `{"allowed":true}`)

		body := fgaSdkClient.ClientBatchCheckClientBody{{User: "user:anne", Relation: "viewer", Object: "document:1"}}
		// The same custom-only headers map is passed to both calls, so a default added to it would be reused
		callerHeaders := map[string]string{"X-Custom": "value"}
		options := fgaSdkClient.ClientBatchCheckClientOptions{
			RequestOptions: fgaSdkClient.RequestOptions{Headers: callerHeaders},
		}
		_, err := client.ClientBatchCheck(context.Background()).Body(body).Options(options).Execute()
		require.NoError(t, err)
		_, err = client.ClientBatchCheck(context.Background()).Body(body).Options(options).Execute()
		require.NoError(t, err)

		requests := recorder.all()
		require.Len(t, requests, 2)
		assert.Equal(t, map[string]string{"X-Custom": "value"}, callerHeaders, "the caller's headers map must not be modified")
		first, second := requests[0].Get(clientBulkRequestIdHeader), requests[1].Get(clientBulkRequestIdHeader)
		assert.Regexp(t, uuidV4Pattern, first)
		assert.Regexp(t, uuidV4Pattern, second)
		assert.NotEqual(t, first, second)
	})
}
