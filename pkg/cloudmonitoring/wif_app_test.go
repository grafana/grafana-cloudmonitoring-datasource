package cloudmonitoring

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The token chain itself (client credentials grant, STS, impersonation, caching)
// is tested in grafana-google-sdk-go. These tests cover how this plugin reads the
// settings, wires the provider in and reports errors.

const testPoolProvider = "projects/1/locations/global/workloadIdentityPools/p/providers/prov"

// failingIdP is an identity provider that refuses the client. It records the
// headers it received.
func failingIdP(t *testing.T) (*httptest.Server, chan http.Header) {
	t.Helper()
	headers := make(chan http.Header, 4)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, headers
}

func validWIFAppConfig(tokenURL string) tokenprovider.WIFAppConfig {
	return tokenprovider.WIFAppConfig{
		PoolProvider:    testPoolProvider,
		IdpTokenURL:     tokenURL,
		IdpClientID:     "id",
		IdpClientSecret: "secret",
		IdpScopes:       []string{"scope"},
	}
}

func TestWIFAppIsNotTokenForwarding(t *testing.T) {
	// Application-identity WIF must not forward headers or be blocked for alerting.
	assert.False(t, isTokenForwardingAuth(workloadIdentityFederationAppAuthentication))
}

func TestResolveAuthenticationType(t *testing.T) {
	tests := []struct{ authType, mode, want string }{
		{workloadIdentityFederationAuthentication, "", workloadIdentityFederationAuthentication},
		{workloadIdentityFederationAuthentication, "user", workloadIdentityFederationAuthentication},
		{workloadIdentityFederationAuthentication, tokenprovider.WIFIdentityModeApplication, workloadIdentityFederationAppAuthentication},
		{workloadIdentityFederationAppAuthentication, "", workloadIdentityFederationAppAuthentication},
		// the mode only applies to WIF
		{jwtAuthentication, tokenprovider.WIFIdentityModeApplication, jwtAuthentication},
		{forwardOAuthIdentityAuthentication, tokenprovider.WIFIdentityModeApplication, forwardOAuthIdentityAuthentication},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, resolveAuthenticationType(tt.authType, tt.mode), "%s/%s", tt.authType, tt.mode)
	}
}

func TestNewDatasourceInfoWIFApplicationMode(t *testing.T) {
	settings := func(authType string) backend.DataSourceInstanceSettings {
		return backend.DataSourceInstanceSettings{
			JSONData: json.RawMessage(`{"authenticationType": "` + authType + `", "wifIdentityMode": "application", "oauthPassThru": true,
				"defaultProject": "p1", "workloadIdentityPoolProvider": "` + testPoolProvider + `",
				"wifServiceAccountEmail": "sa@p1.iam.gserviceaccount.com", "wifIdpTokenUrl": "https://idp.example/token",
				"wifIdpClientId": "cid", "wifIdpScopes": ["api://app/.default"]}`),
			DecryptedSecureJSONData: map[string]string{tokenprovider.WIFAppClientSecretKey: "shh"},
		}
	}
	// Both spellings resolve to the same application-identity configuration.
	for _, authType := range []string{workloadIdentityFederationAuthentication, workloadIdentityFederationAppAuthentication} {
		dsInfo, err := newDatasourceInfo(*httpclient.NewProvider(), context.Background(), settings(authType))
		require.NoError(t, err, authType)
		assert.Equal(t, workloadIdentityFederationAppAuthentication, dsInfo.authenticationType)
		assert.False(t, dsInfo.oauthPassThru, "application identity must not be treated as token forwarding")
		assert.Equal(t, testPoolProvider, dsInfo.wifApp.PoolProvider)
		assert.Equal(t, "sa@p1.iam.gserviceaccount.com", dsInfo.wifApp.ServiceAccountEmail)
		assert.Equal(t, "https://idp.example/token", dsInfo.wifApp.IdpTokenURL)
		assert.Equal(t, "cid", dsInfo.wifApp.IdpClientID)
		assert.Equal(t, "shh", dsInfo.wifApp.IdpClientSecret)
		assert.Equal(t, []string{"api://app/.default"}, dsInfo.wifApp.IdpScopes)
		require.NoError(t, dsInfo.wifApp.Validate())
	}
}

func TestWIFApplicationModeMisconfiguration(t *testing.T) {
	// Values like the ones a user might type while trying the editor out.
	dsInfo, err := newDatasourceInfo(*httpclient.NewProvider(), context.Background(), backend.DataSourceInstanceSettings{
		JSONData: json.RawMessage(`{"authenticationType": "workloadIdentityFederation", "wifIdentityMode": "application",
			"defaultProject": "p1", "workloadIdentityPoolProvider": "1", "wifIdpTokenUrl": "1", "wifIdpClientId": "2", "wifIdpScopes": ["4"]}`),
		DecryptedSecureJSONData: map[string]string{tokenprovider.WIFAppClientSecretKey: "s"},
	})
	require.NoError(t, err, "a misconfigured data source must still be created so CheckHealth can explain the problem")

	t.Run("health check names the problem", func(t *testing.T) {
		ds := &DataSource{info: dsInfo, logger: backend.NewLoggerWith("logger", "test")}
		res, err := ds.CheckHealth(context.Background(), &backend.CheckHealthRequest{
			PluginContext: backend.PluginContext{DataSourceInstanceSettings: &backend.DataSourceInstanceSettings{}},
		})
		require.NoError(t, err)
		assert.Equal(t, backend.HealthStatusError, res.Status)
		assert.Contains(t, res.Message, "not configured correctly")
		assert.Contains(t, res.Message, `invalid wifIdpTokenUrl "1"`)
	})

	t.Run("requests fail with the same cause as a downstream error, without calling out", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "https://monitoring.invalid/v3/projects/p1/metricDescriptors", nil)
		require.NoError(t, err)
		_, err = dsInfo.services[cloudMonitor].client.Do(req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid wifIdpTokenUrl")
		assert.True(t, backend.IsDownstreamError(err))
	})

	t.Run("missing fields are listed", func(t *testing.T) {
		dsInfo, err := newDatasourceInfo(*httpclient.NewProvider(), context.Background(), backend.DataSourceInstanceSettings{
			JSONData: json.RawMessage(`{"authenticationType": "workloadIdentityFederation", "wifIdentityMode": "application", "defaultProject": "p1"}`),
		})
		require.NoError(t, err)
		err = dsInfo.wifApp.Validate()
		require.Error(t, err)
		for _, field := range []string{"workloadIdentityPoolProvider", "wifIdpTokenUrl", "wifIdpClientId", tokenprovider.WIFAppClientSecretKey, "wifIdpScopes"} {
			assert.Contains(t, err.Error(), field)
		}
	})
}

func TestWIFAppTokenCallsSkipDataSourceMiddlewares(t *testing.T) {
	idp, idpHeaders := failingIdP(t)
	model := &datasourceInfo{
		authenticationType: workloadIdentityFederationAppAuthentication,
		wifApp:             validWIFAppConfig(idp.URL),
	}
	// Options as settings.HTTPClientOptions returns them: Middlewares is nil, and
	// the data source's custom headers and basic auth credentials are in Header
	// and BasicAuth, for the default middlewares to add to Google API requests.
	opts := httpclient.Options{
		Header:    http.Header{"X-Custom-Header": []string{"for-google-apis"}},
		BasicAuth: &httpclient.BasicAuthOptions{User: "ds-user", Password: "ds-password"},
		// Trust the test server's certificate. The token client keeps the data
		// source's TLS settings, which is what this hook stands in for.
		ConfigureTLSConfig: func(_ httpclient.Options, c *tls.Config) { c.InsecureSkipVerify = true }, //nolint:gosec
	}

	client, err := newHTTPClient(model, opts, httpclient.NewProvider(), cloudMonitor)
	require.NoError(t, err)
	_, err = client.Get("https://monitoring.invalid/v3/projects/p1/metricDescriptors")
	require.Error(t, err)

	var tokenErr *tokenprovider.TokenRetrievalError
	require.True(t, errors.As(err, &tokenErr), "the identity provider should have been called: %v", err)

	// oauth2 tries the client ID and secret in an Authorization header first, then
	// in the body, so the identity provider is called more than once.
	close(idpHeaders)
	calls := 0
	for got := range idpHeaders {
		calls++
		assert.Empty(t, got.Get("X-Custom-Header"), "data source headers must not be sent to the identity provider")
		if user, _, ok := (&http.Request{Header: got}).BasicAuth(); ok {
			assert.Equal(t, "id", user, "only the identity provider client ID may be sent as basic auth")
		}
	}
	assert.Positive(t, calls)
}

func TestCheckHealthWIFApplicationMode(t *testing.T) {
	check := func(t *testing.T, client *http.Client, gcmURL string) *backend.CheckHealthResult {
		t.Helper()
		ds := &DataSource{
			info: &datasourceInfo{
				authenticationType: workloadIdentityFederationAppAuthentication,
				defaultProject:     "p1",
				// A valid config, so the request (and its token errors) are what's tested.
				wifApp:   validWIFAppConfig("https://idp.example/token"),
				services: map[string]datasourceService{cloudMonitor: {url: gcmURL, client: client}},
			},
			logger: backend.NewLoggerWith("logger", "test"),
		}
		res, err := ds.CheckHealth(context.Background(), &backend.CheckHealthRequest{
			PluginContext: backend.PluginContext{DataSourceInstanceSettings: &backend.DataSourceInstanceSettings{}},
		})
		require.NoError(t, err, "errors must be reported in the result, not as a plugin error")
		require.NotNil(t, res)
		return res
	}

	t.Run("reports token errors with the underlying cause", func(t *testing.T) {
		idp, _ := failingIdP(t)
		cfg := validWIFAppConfig(idp.URL)
		cfg.HTTPClient = idp.Client()
		provider, err := tokenprovider.NewWIFAppAccessTokenProvider(tokenprovider.Config{Scopes: []string{cloudMonitorScope}, WIFAppConfig: &cfg})
		require.NoError(t, err)
		client, err := httpclient.NewProvider().New(httpclient.Options{Middlewares: []httpclient.Middleware{tokenprovider.AuthMiddleware(provider)}})
		require.NoError(t, err)

		res := check(t, client, "https://gcm.invalid")
		assert.Equal(t, backend.HealthStatusError, res.Status)
		assert.Contains(t, res.Message, "Workload Identity Federation (application) could not get a Google access token")
		assert.Contains(t, res.Message, "identity provider")
		assert.Contains(t, res.Message, "invalid_client")
		assert.NotContains(t, res.Message, `Get "`)
	})

	t.Run("does not blame WIF when Cloud Monitoring itself is unreachable", func(t *testing.T) {
		gcm := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		gcmURL := gcm.URL
		gcm.Close()

		res := check(t, http.DefaultClient, gcmURL)
		assert.Equal(t, backend.HealthStatusError, res.Status)
		assert.NotContains(t, res.Message, "could not get a Google access token")
		assert.Contains(t, res.Message, "connection refused")
	})

	for status, want := range map[int]string{
		http.StatusUnauthorized: "401 Unauthorized: Google rejected the Workload Identity Federation (application) token",
		http.StatusForbidden:    "application's federated principal",
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			gcm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
			defer gcm.Close()
			res := check(t, http.DefaultClient, gcm.URL)
			assert.Equal(t, backend.HealthStatusError, res.Status)
			assert.Contains(t, res.Message, want)
			assert.NotContains(t, res.Message, "Google OAuth")
		})
	}
}
