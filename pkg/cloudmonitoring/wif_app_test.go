package cloudmonitoring

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAudience = "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/prov"

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// fakeEndpoints starts a fake IdP, STS and IAM Credentials server.
type fakeEndpoints struct {
	idp, sts, iam *httptest.Server
	idpCalls      atomic.Int32
	stsCalls      atomic.Int32
	idpForm       url.Values
	idpBasicID    string
	idpBasicPass  string
	stsForm       url.Values
}

func newFakeEndpoints(t *testing.T) *fakeEndpoints {
	t.Helper()
	f := &fakeEndpoints{}
	f.idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.idpCalls.Add(1)
		require.NoError(t, r.ParseForm())
		f.idpForm = r.PostForm
		f.idpBasicID, f.idpBasicPass, _ = r.BasicAuth()
		writeJSON(w, map[string]any{"access_token": "idp-app-jwt", "token_type": "Bearer", "expires_in": 3600})
	}))
	f.sts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.stsCalls.Add(1)
		require.NoError(t, r.ParseForm())
		f.stsForm = r.PostForm
		writeJSON(w, map[string]any{"access_token": "federated-token", "token_type": "Bearer", "expires_in": 3600, "issued_token_type": "urn:ietf:params:oauth:token-type:access_token"})
	}))
	f.iam = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer federated-token", r.Header.Get("Authorization"))
		writeJSON(w, map[string]any{"accessToken": "impersonated-token", "expireTime": "2099-01-01T00:00:00Z"})
	}))
	t.Cleanup(func() { f.idp.Close(); f.sts.Close(); f.iam.Close() })
	return f
}

func (f *fakeEndpoints) config() wifAppConfig {
	return wifAppConfig{
		Audience:        testAudience,
		IdpTokenURL:     f.idp.URL,
		IdpClientID:     "client-id",
		IdpClientSecret: "client-secret",
		IdpScopes:       []string{"api://app/.default"},
		stsURL:          f.sts.URL,
	}
}

// authHeaderSeenBy runs one request through the middleware and returns the
// Authorization header that reached the downstream server.
func authHeaderSeenBy(t *testing.T, cfg wifAppConfig) string {
	t.Helper()
	got := make(chan string, 2)
	gcm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Authorization")
	}))
	defer gcm.Close()

	mw, err := newWIFAppMiddleware(cfg, []string{cloudMonitorScope})
	require.NoError(t, err)
	client, err := httpclient.NewProvider().New(httpclient.Options{Middlewares: []httpclient.Middleware{mw}})
	require.NoError(t, err)

	for i := 0; i < 2; i++ {
		res, err := client.Get(gcm.URL)
		require.NoError(t, err)
		_ = res.Body.Close()
	}
	<-got
	return <-got
}

func TestWIFAppMiddleware(t *testing.T) {
	t.Run("exchanges an application token at STS without a user session", func(t *testing.T) {
		f := newFakeEndpoints(t)
		header := authHeaderSeenBy(t, f.config())

		assert.Equal(t, "Bearer federated-token", header)
		assert.Equal(t, "client_credentials", f.idpForm.Get("grant_type"))
		// The client authenticates with HTTP Basic or in the body, depending on auto-detection.
		id, secret := f.idpBasicID, f.idpBasicPass
		if id == "" {
			id, secret = f.idpForm.Get("client_id"), f.idpForm.Get("client_secret")
		}
		assert.Equal(t, "client-id", id)
		assert.Equal(t, "client-secret", secret)
		assert.Equal(t, "api://app/.default", f.idpForm.Get("scope"))

		assert.Equal(t, "idp-app-jwt", f.stsForm.Get("subject_token"))
		assert.Equal(t, jwtSubjectTokenType, f.stsForm.Get("subject_token_type"))
		assert.Equal(t, testAudience, f.stsForm.Get("audience"))
		assert.Equal(t, "https://www.googleapis.com/auth/cloud-platform", f.stsForm.Get("scope"))
	})

	t.Run("caches tokens across requests", func(t *testing.T) {
		f := newFakeEndpoints(t)
		authHeaderSeenBy(t, f.config())
		assert.EqualValues(t, 1, f.idpCalls.Load())
		assert.EqualValues(t, 1, f.stsCalls.Load())
	})

	t.Run("impersonates the service account when configured", func(t *testing.T) {
		f := newFakeEndpoints(t)
		cfg := f.config()
		cfg.ServiceAccountEmail = "sa@proj.iam.gserviceaccount.com"
		cfg.impersonationURL = f.iam.URL
		assert.Equal(t, "Bearer impersonated-token", authHeaderSeenBy(t, cfg))
	})

	t.Run("reports missing configuration", func(t *testing.T) {
		_, err := newWIFAppMiddleware(wifAppConfig{}, nil)
		require.Error(t, err)
		for _, field := range []string{"workloadIdentityPoolProvider", "wifIdpTokenUrl", "wifIdpClientId", wifClientSecretKey, "wifIdpScopes"} {
			assert.Contains(t, err.Error(), field)
		}
	})

	t.Run("rejects a token URL that is not an absolute http(s) URL", func(t *testing.T) {
		f := newFakeEndpoints(t)
		for _, bad := range []string{"login.example.com/token", "/oauth2/token", "ftp://idp/token"} {
			cfg := f.config()
			cfg.IdpTokenURL = bad
			_, err := newWIFAppMiddleware(cfg, nil)
			require.Error(t, err, bad)
			assert.Contains(t, err.Error(), "wifIdpTokenUrl", bad)
		}
	})

	t.Run("surfaces IdP failures", func(t *testing.T) {
		f := newFakeEndpoints(t)
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		}))
		defer bad.Close()
		cfg := f.config()
		cfg.IdpTokenURL = bad.URL

		mw, err := newWIFAppMiddleware(cfg, []string{cloudMonitorScope})
		require.NoError(t, err)
		client, err := httpclient.NewProvider().New(httpclient.Options{Middlewares: []httpclient.Middleware{mw}})
		require.NoError(t, err)
		_, err = client.Get(f.sts.URL)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "identity provider")
	})
}

func TestWIFAppIsNotTokenForwarding(t *testing.T) {
	// Application-identity WIF must not forward headers or be blocked for alerting.
	assert.False(t, isTokenForwardingAuth(workloadIdentityFederationAppAuthentication))
}

func TestResolveAuthenticationType(t *testing.T) {
	tests := []struct{ authType, mode, want string }{
		{workloadIdentityFederationAuthentication, "", workloadIdentityFederationAuthentication},
		{workloadIdentityFederationAuthentication, "user", workloadIdentityFederationAuthentication},
		{workloadIdentityFederationAuthentication, wifIdentityModeApplication, workloadIdentityFederationAppAuthentication},
		{workloadIdentityFederationAppAuthentication, "", workloadIdentityFederationAppAuthentication},
		// the mode only applies to WIF
		{jwtAuthentication, wifIdentityModeApplication, jwtAuthentication},
		{forwardOAuthIdentityAuthentication, wifIdentityModeApplication, forwardOAuthIdentityAuthentication},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, resolveAuthenticationType(tt.authType, tt.mode), "%s/%s", tt.authType, tt.mode)
	}
}

func TestNormalizeAudience(t *testing.T) {
	const name = "projects/1/locations/global/workloadIdentityPools/p/providers/prov"
	assert.Equal(t, "//iam.googleapis.com/"+name, normalizeAudience(name, ""))
	assert.Equal(t, "//iam.googleapis.com/"+name, normalizeAudience(" /"+name+" ", ""))
	assert.Equal(t, "//iam.s3nsapis.fr/"+name, normalizeAudience(name, "s3nsapis.fr"))
	assert.Equal(t, testAudience, normalizeAudience(testAudience, ""))
	assert.Equal(t, "//iam.googleapis.com/"+name, normalizeAudience("https://iam.googleapis.com/"+name, ""))
	assert.Equal(t, "", normalizeAudience("", ""))
}

func TestNewDatasourceInfoWIFApplicationMode(t *testing.T) {
	settings := func(authType string) backend.DataSourceInstanceSettings {
		return backend.DataSourceInstanceSettings{
			JSONData: json.RawMessage(`{"authenticationType": "` + authType + `", "wifIdentityMode": "application", "oauthPassThru": true,
				"defaultProject": "p1", "workloadIdentityPoolProvider": "projects/1/locations/global/workloadIdentityPools/p/providers/prov",
				"wifServiceAccountEmail": "sa@p1.iam.gserviceaccount.com", "wifIdpTokenUrl": "https://idp.example/token",
				"wifIdpClientId": "cid", "wifIdpScopes": ["api://app/.default"]}`),
			DecryptedSecureJSONData: map[string]string{wifClientSecretKey: "shh"},
		}
	}
	// Both spellings resolve to the same application-identity configuration.
	for _, authType := range []string{workloadIdentityFederationAuthentication, workloadIdentityFederationAppAuthentication} {
		dsInfo, err := newDatasourceInfo(*httpclient.NewProvider(), context.Background(), settings(authType))
		require.NoError(t, err, authType)
		assert.Equal(t, workloadIdentityFederationAppAuthentication, dsInfo.authenticationType)
		assert.False(t, dsInfo.oauthPassThru, "application identity must not be treated as token forwarding")
		assert.Equal(t, "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/prov", dsInfo.wifApp.Audience)
		assert.Equal(t, "sa@p1.iam.gserviceaccount.com", dsInfo.wifApp.ServiceAccountEmail)
		assert.Equal(t, "shh", dsInfo.wifApp.IdpClientSecret)
		assert.Equal(t, []string{"api://app/.default"}, dsInfo.wifApp.IdpScopes)
	}
}

func TestWIFApplicationModeMisconfiguration(t *testing.T) {
	// Values like the ones a user might type while trying the editor out.
	dsInfo, err := newDatasourceInfo(*httpclient.NewProvider(), context.Background(), backend.DataSourceInstanceSettings{
		JSONData: json.RawMessage(`{"authenticationType": "workloadIdentityFederation", "wifIdentityMode": "application",
			"defaultProject": "p1", "workloadIdentityPoolProvider": "1", "wifIdpTokenUrl": "1", "wifIdpClientId": "2", "wifIdpScopes": ["4"]}`),
		DecryptedSecureJSONData: map[string]string{wifClientSecretKey: "s"},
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
		err = dsInfo.wifApp.validate()
		require.Error(t, err)
		for _, field := range []string{"workloadIdentityPoolProvider", "wifIdpTokenUrl", "wifIdpClientId", wifClientSecretKey, "wifIdpScopes"} {
			assert.Contains(t, err.Error(), field)
		}
	})
}

func TestCheckHealthWIFApplicationMode(t *testing.T) {
	check := func(t *testing.T, client *http.Client, gcmURL string) *backend.CheckHealthResult {
		t.Helper()
		ds := &DataSource{
			info: &datasourceInfo{
				authenticationType: workloadIdentityFederationAppAuthentication,
				defaultProject:     "p1",
				// A valid config, so the request (and its token errors) are what's tested.
				wifApp: wifAppConfig{
					Audience: testAudience, IdpTokenURL: "https://idp.example/token", IdpClientID: "id",
					IdpClientSecret: "secret", IdpScopes: []string{"scope"},
				},
				services: map[string]datasourceService{cloudMonitor: {url: gcmURL, client: client}},
			},
			logger: backend.NewLoggerWith("logger", "test"),
		}
		res, err := ds.CheckHealth(context.Background(), &backend.CheckHealthRequest{
			PluginContext: backend.PluginContext{DataSourceInstanceSettings: &backend.DataSourceInstanceSettings{}},
		})
		require.NoError(t, err, "token errors must be reported in the result, not as a plugin error")
		require.NotNil(t, res)
		return res
	}

	t.Run("reports token errors with the underlying cause", func(t *testing.T) {
		f := newFakeEndpoints(t)
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		}))
		defer bad.Close()
		cfg := f.config()
		cfg.IdpTokenURL = bad.URL
		mw, err := newWIFAppMiddleware(cfg, []string{cloudMonitorScope})
		require.NoError(t, err)
		client, err := httpclient.NewProvider().New(httpclient.Options{Middlewares: []httpclient.Middleware{mw}})
		require.NoError(t, err)

		res := check(t, client, "http://gcm.invalid")
		assert.Equal(t, backend.HealthStatusError, res.Status)
		assert.Contains(t, res.Message, "Workload Identity Federation (application)")
		assert.Contains(t, res.Message, "invalid_client")
		assert.NotContains(t, res.Message, `Get "`)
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
