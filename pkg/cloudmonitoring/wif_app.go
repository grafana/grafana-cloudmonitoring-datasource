package cloudmonitoring

import (
	"fmt"
	"net/http"

	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
)

// workloadIdentityFederationAppAuthentication is the internal auth type for
// Workload Identity Federation with an application identity: an identity provider
// application (for example an Entra ID service principal or an Okta service app)
// is federated instead of the signed-in user. The token chain is implemented by
// grafana-google-sdk-go, so it works without a user session (alerting, scheduled
// reports, public dashboards).
//
// It is also accepted as an authenticationType value, as an alias for
// authenticationType "workloadIdentityFederation" with wifIdentityMode
// "application".
const workloadIdentityFederationAppAuthentication = tokenprovider.AuthTypeWIFApp

// The configuration and token error messages, and the advice for a 401, come from
// grafana-google-sdk-go, so they read the same in every Google data source. The
// 403 advice names the role Cloud Monitoring needs.
const (
	wifAppUnauthorizedMessage = "401 Unauthorized: Google rejected the Workload Identity Federation (application) token. " +
		tokenprovider.WIFAppUnauthorizedHint
	wifAppForbiddenMessage = "403 Forbidden: Permission denied. Make sure the application's federated principal " +
		"(or the impersonated service account) has the Monitoring Viewer role on the default project."
)

// wifAppHealthErrorMessage describes a request that failed in application mode.
// Only token errors (identity provider, STS, impersonation) are described as WIF
// problems; other transport errors, such as an unreachable Cloud Monitoring
// endpoint, are reported as they are.
func wifAppHealthErrorMessage(err error) string {
	if msg, ok := tokenprovider.WIFAppTokenErrorMessage(err); ok {
		return msg
	}
	return err.Error()
}

// resolveAuthenticationType maps the stored authenticationType and wifIdentityMode
// onto the auth type the backend switches on.
func resolveAuthenticationType(authType, wifMode string) string {
	if tokenprovider.IsWIFApplicationIdentity(authType, wifMode) {
		return workloadIdentityFederationAppAuthentication
	}
	return authType
}

// newWIFAppMiddleware builds the auth middleware for one route. The identity
// provider, STS and IAM Credentials calls use the data source's HTTP client
// options, so its proxy settings apply to them too.
func newWIFAppMiddleware(model *datasourceInfo, routePath string, opts httpclient.Options) (httpclient.Middleware, error) {
	tokenClient, err := newWIFAppTokenHTTPClient(opts)
	if err != nil {
		return nil, err
	}
	cfg := model.wifApp
	cfg.HTTPClient = tokenClient

	provider, err := tokenprovider.NewWIFAppAccessTokenProvider(tokenprovider.Config{
		RoutePath:         routePath,
		RouteMethod:       routes[routePath].method,
		DataSourceID:      model.id,
		DataSourceUpdated: model.updated,
		Scopes:            routes[routePath].scopes,
		WIFAppConfig:      &cfg,
	})
	if err != nil {
		// Don't fail instance creation: CheckHealth reports the problem by name,
		// and queries fail with the same error.
		return wifAppConfigErrorMiddleware(err), nil
	}
	return tokenprovider.AuthMiddleware(provider), nil
}

// newWIFAppTokenHTTPClient returns the client for the token calls. It keeps the
// data source's TLS, timeout and proxy settings, but none of its middlewares, so
// custom headers and other request changes meant for the Google APIs are not
// sent to the identity provider.
func newWIFAppTokenHTTPClient(opts httpclient.Options) (*http.Client, error) {
	opts.Middlewares = []httpclient.Middleware{}
	opts.ConfigureMiddleware = nil
	opts.ForwardHTTPHeaders = false
	transport, err := httpclient.GetTransport(opts)
	if err != nil {
		return nil, fmt.Errorf("creating the workload identity federation token client: %w", err)
	}
	return &http.Client{Transport: transport}, nil
}

// wifAppConfigErrorMiddleware fails every request with a configuration error.
// It is used instead of failing data source instance creation, which Grafana
// only reports as a generic "Plugin health check failed": this way CheckHealth
// can name the misconfigured field, and queries fail with the same cause.
func wifAppConfigErrorMiddleware(cfgErr error) httpclient.Middleware {
	// A Go error string (lowercase, no trailing period); CheckHealth shows the
	// user-facing tokenprovider.WIFAppConfigErrorMessage instead.
	err := backend.DownstreamError(fmt.Errorf("workload identity federation (application) is not configured correctly: %w", cfgErr))
	return httpclient.NamedMiddlewareFunc("wif-app-config-error", func(_ httpclient.Options, _ http.RoundTripper) http.RoundTripper {
		return httpclient.RoundTripperFunc(func(*http.Request) (*http.Response, error) {
			return nil, err
		})
	})
}
