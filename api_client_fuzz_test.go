package openfga

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openfga/go-sdk/internal/constants"
)

// FuzzHandleAPIError builds SDK errors from arbitrary HTTP error responses and checks that a retryable one never waits outside (0, 1800s] on any retry.
func FuzzHandleAPIError(f *testing.F) {
	const storeID = "01GXSB9YR785C4FYS3C0RTG7B2"

	f.Add([]byte("HTTP/1.1 400 Bad Request\r\nContent-Type: application/json\r\n\r\n"+`{"code":"validation_error","message":"invalid relation 'viewer'"}`), uint8(0))
	f.Add([]byte("HTTP/1.1 404 Not Found\r\nContent-Type: application/json\r\nFga-Request-Id: 6d4f8a7e-1f9b-4c1e-9a55-2f3c8b1d0e7a\r\n\r\n"+`{"code":"store_id_not_found","message":"store not found"}`), uint8(1))
	f.Add([]byte("HTTP/1.1 429 Too Many Requests\r\nContent-Type: application/json\r\nRetry-After: 5\r\nX-RateLimit-Limit: 100\r\nX-RateLimit-Reset: 5\r\n\r\n"+`{"code":"rate_limit_exceeded","message":"Rate Limit exceeded"}`), uint8(2))
	f.Add([]byte("HTTP/1.1 500 Internal Server Error\r\nContent-Type: application/json\r\nRetry-After: Wed, 21 Oct 2015 07:28:00 GMT\r\n\r\n"+`{"code":"internal_error","message":"Internal Server Error"}`), uint8(5))
	f.Add([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/html\r\n\r\n<html><body><h1>502 Bad Gateway</h1></body></html>"), uint8(9))
	f.Add([]byte("HTTP/1.1 503 Service Unavailable\r\nContent-Type: application/xml\r\nRetry-After: 120\r\n\r\n<error><code>unavailable</code></error>"), uint8(14))

	client := NewAPIClient(&Configuration{ApiUrl: constants.TestApiUrl})
	req, err := http.NewRequest(http.MethodPost, constants.TestApiUrl+"/stores/"+storeID+"/check", nil)
	require.NoError(f, err)

	f.Fuzz(func(t *testing.T, raw []byte, retryCount uint8) {
		resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(raw)), req)
		if err != nil {
			return
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode < http.StatusMultipleChoices {
			return
		}

		err = client.handleAPIError(resp, body, nil, "Check", storeID)
		require.Error(t, err)

		var retryable interface {
			ShouldRetry() bool
			GetTimeToWait(int, RetryParams) time.Duration
		}
		if errors.As(err, &retryable) && retryable.ShouldRetry() {
			retryParams := RetryParams{MaxRetry: constants.RetryMaxAllowedNumber, MinWaitInMs: constants.DefaultMinWaitInMs}
			wait := retryable.GetTimeToWait(int(retryCount)%constants.RetryMaxAllowedNumber, retryParams)
			require.Positive(t, wait)
			require.LessOrEqual(t, wait, constants.RetryHeaderMaxAllowableDurationInSec*time.Second)
		}
	})
}
