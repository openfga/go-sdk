package credentials

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// FuzzValidateCredentialsConfig checks that any token issuer is either rejected or turned into an http(s) token URL that validates again unchanged.
func FuzzValidateCredentialsConfig(f *testing.F) {
	f.Add("issuer.fga.example")
	f.Add("https://issuer.fga.example")
	f.Add("https://issuer.fga.example:8080/")
	f.Add("issuer.fga.example/some_endpoint")
	f.Add("http://localhost:8080/realms/openfga/protocol/openid-connect/token")
	f.Add("ftp://issuer.fga.example")
	f.Add("issuer.fga.example ")

	f.Fuzz(func(t *testing.T, issuer string) {
		creds := &Credentials{
			Method: CredentialsMethodClientCredentials,
			Config: &Config{
				ClientCredentialsApiTokenIssuer: issuer,
				ClientCredentialsClientId:       "client-id",
				ClientCredentialsClientSecret:   "client-secret",
			},
		}
		if creds.ValidateCredentialsConfig() != nil {
			return
		}

		tokenURL := creds.Config.ClientCredentialsApiTokenIssuer
		u, err := url.Parse(tokenURL)
		require.NoError(t, err)
		require.Contains(t, []string{"http", "https"}, u.Scheme)
		require.NotEmpty(t, u.Host)

		require.NoError(t, creds.ValidateCredentialsConfig())
		require.Equal(t, tokenURL, creds.Config.ClientCredentialsApiTokenIssuer)
	})
}
