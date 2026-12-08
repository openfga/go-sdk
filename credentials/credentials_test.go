package credentials

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateCredentialsConfigRejectsInvalidTokenIssuer(t *testing.T) {
	t.Parallel()

	for _, issuer := range []string{
		"issuer.fga.example ", // trailing space, e.g. from an environment variable
		"https://",
		"https:///oauth/token",
		"https:client-id:example-secret@issuer.fga.example",
		"example-secret@issuer fga.example",
	} {
		t.Run(issuer, func(t *testing.T) {
			t.Parallel()

			creds := &Credentials{
				Method: CredentialsMethodClientCredentials,
				Config: &Config{
					ClientCredentialsApiTokenIssuer: issuer,
					ClientCredentialsClientId:       "client-id",
					ClientCredentialsClientSecret:   "client-secret",
				},
			}

			err := creds.ValidateCredentialsConfig()
			require.ErrorContains(t, err, "invalid CredentialsConfig.ApiTokenIssuer")
			require.NotContains(t, err.Error(), "example-secret")
		})
	}
}
