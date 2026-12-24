package client

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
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
