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

			require.ErrorContains(t, creds.ValidateCredentialsConfig(), "invalid CredentialsConfig.ApiTokenIssuer")
		})
	}
}
