package errorhandling_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"

	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
)

func Example() {
	// Stand in for an OpenFGA server that rejects the tuple.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Fga-Request-Id", "example-request")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"code":"write_failed_due_to_invalid_input","message":"invalid tuple"}`)
	}))
	defer server.Close()

	fga, err := client.NewSdkClient(&client.ClientConfiguration{
		ApiUrl:  server.URL,
		StoreId: "01H0H015178Y2V4CX10C2KGHF4",
	})
	if err != nil {
		fmt.Println(err)
		return
	}

	_, err = fga.Write(context.Background()).Body(client.ClientWriteRequest{
		Writes: []client.ClientTupleKey{{User: "user:anne", Relation: "viewer", Object: "document:roadmap"}},
	}).Execute()
	if err != nil {
		describeWriteError(err)
	}

	// Output:
	// HTTP 400, request ID: example-request
	// Invalid write: write_failed_due_to_invalid_input
}

func describeWriteError(err error) {
	// The SDK's HTTP error types share these methods, including for 401, 403, 404 and 5xx.
	var response interface {
		ResponseStatusCode() int
		RequestId() string
	}
	if errors.As(err, &response) {
		fmt.Printf("HTTP %d, request ID: %s\n", response.ResponseStatusCode(), response.RequestId())
	}

	var validation openfga.FgaApiValidationError
	var limited openfga.FgaApiRateLimitExceededError
	var transport *url.Error
	switch {
	case errors.As(err, &validation):
		// HTTP 400 and 422 carry a typed OpenFGA error code.
		if validation.ResponseCode() == openfga.ERRORCODE_WRITE_FAILED_DUE_TO_INVALID_INPUT {
			fmt.Println("Invalid write:", validation.ResponseCode())
			return
		}
		fmt.Println("Validation error:", validation.ResponseCode())
	case errors.As(err, &limited):
		fmt.Printf("Rate limited, retry delay: %d ms\n", limited.RetryAfterDurationInMs())
	case errors.As(err, &transport):
		fmt.Println("Request failed:", transport.Err)
	default:
		fmt.Println(err)
	}
}
