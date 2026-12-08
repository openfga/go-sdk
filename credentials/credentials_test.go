package credentials

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateCredentialsConfigRejectsInvalidTokenIssuer(t *testing.T) {
	t.Parallel()

	// The exact messages also show that no part of the issuer, such as embedded
	// credentials, ends up in the error.
	for issuer, reason := range map[string]string{
		"issuer.fga.example ":                                   "issuer is not a valid URL", // trailing space, e.g. from an environment variable
		"example-secret@issuer fga.example":                     "issuer is not a valid URL",
		"https://client-id:example%zzsecret@issuer.fga.example": "issuer is not a valid URL",
		"https://":             "issuer has no host",
		"https:///oauth/token": "issuer has no host",
		"https:client-id:example-secret@issuer.fga.example": "issuer has no host",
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

			require.EqualError(t, creds.ValidateCredentialsConfig(), "invalid CredentialsConfig.ApiTokenIssuer: "+reason)
		})
	}
}
