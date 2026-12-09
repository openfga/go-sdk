package openfga

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// FuzzProcessStreamingResponseRaw checks that any NDJSON body ends the stream with at most one error and only yields JSON copied in order from the body.
func FuzzProcessStreamingResponseRaw(f *testing.F) {
	f.Add([]byte(`{"result":{"object":"document:1"}}` + "\n" + `{"result":{"object":"document:2"}}` + "\n"))
	f.Add([]byte(`{"result":{"object":"document:1"}}` + "\r\n\r\n" + `{"error":{"code":500,"message":"internal error"}}` + "\n"))
	f.Add([]byte(`{"result":null}` + "\n" + `{"result":{"object":"document:1"}}`))
	f.Add([]byte(`{"result":{"object":"document:1"}` + "\n"))

	f.Fuzz(func(t *testing.T, body []byte) {
		resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}
		channel, err := processStreamingResponseRaw(context.Background(), resp, DefaultStreamBufferSize)
		require.NoError(t, err)
		defer channel.Close()

		rest := body
		for result := range channel.Results {
			require.True(t, json.Valid(result), "result %q is not valid JSON", result)
			i := bytes.Index(rest, result)
			require.GreaterOrEqual(t, i, 0, "result %q is not an in-order slice of the body", result)
			rest = rest[i+len(result):]
		}

		errs := 0
		for range channel.Errors {
			errs++
		}
		require.LessOrEqual(t, errs, 1)
	})
}
