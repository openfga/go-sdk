package client

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateCorrelationIds(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		ids     []string
		wantErr string
	}{
		{name: "valid", ids: []string{"a", "B_2", "c-3", strings.Repeat("x", 36)}},
		{name: "missing", ids: []string{"a", ""}, wantErr: `CorrelationId is required: it must match ^[\w\d-]{1,36}$`},
		{name: "invalid", ids: []string{"a b"}, wantErr: `CorrelationId (a b) is invalid: it must match ^[\w\d-]{1,36}$`},
		{name: "too long", ids: []string{strings.Repeat("x", 37)}, wantErr: "is invalid"},
		{name: "duplicate", ids: []string{"a", "b", "a"}, wantErr: "Duplicate CorrelationId (a) provided"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			checks := make([]ClientBatchCheckItem, len(tc.ids))
			for i, id := range tc.ids {
				checks[i].CorrelationId = id
			}

			err := validateCorrelationIds(checks)

			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			var invalid FgaInvalidError
			require.ErrorAs(t, err, &invalid)
			assert.Equal(t, "CorrelationId", invalid.Param())
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}
