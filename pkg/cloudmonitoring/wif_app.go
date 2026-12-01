package cloudmonitoring

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
	"golang.org/x/oauth2/google/externalaccount"
)

const (
	// wifIdentityModeApplication is the value of jsonData.wifIdentityMode that
	// selects application-identity federation under
	// authenticationType "workloadIdentityFederation". An empty or "user" mode
	// keeps the original behaviour (forward the signed-in user's token).
	wifIdentityModeApplication = "application"

	// workloadIdentityFederationAppAuthentication is the internal auth type for
	// application-identity federation: an application (e.g. an Entra ID service
	// principal or an Okta service app) is federated instead of the signed-in user.
	// The plugin fetches the IdP token itself with the OAuth2 client credentials
	// grant, so it works without a user session (alerting, scheduled reports,
	// public dashboards).
	//
	// It is also accepted as an authenticationType value, as an alias for
	// authenticationType "workloadIdentityFederation" with wifIdentityMode
	// "application", so provisioning can move to it later without a migration.
	workloadIdentityFederationAppAuthentication = "workloadIdentityFederationApp"

	wifClientSecretKey = "wifIdpClientSecret"

	// wifHTTPTimeout bounds each call to the IdP, STS and IAM Credentials. oauth2
	// otherwise uses http.DefaultClient, which has no timeout, so a hung endpoint
	// would hang every query.
	wifHTTPTimeout = 30 * time.Second

	cloudPlatformScope  = "https://www.googleapis.com/auth/cloud-platform"
	jwtSubjectTokenType = "urn:ietf:params:oauth:token-type:jwt"
	stsTokenPath        = "https://sts.%s/v1/token"
	impersonationURL    = "https://iamcredentials.%s/v1/projects/-/serviceAccounts/%s:generateAccessToken"
)

const (
	wifAppConfigErrorMessage = "Workload Identity Federation (application) is not configured correctly: %s."
	wifAppTokenErrorMessage  = "Workload Identity Federation (application) could not get a Google access token: %s. " +
		"Check the identity provider token URL, client ID, client secret and scopes; that the workload identity pool provider " +
		"trusts the application token (issuer, allowed audiences, attribute condition); and, when a service account email is set, " +
		"that the federated principal has the Workload Identity User role on it."
	wifAppUnauthorizedMessage = "401 Unauthorized: Google rejected the Workload Identity Federation (application) token. " +
		"Verify the workload identity pool provider and, if set, the service account email."
	wifAppForbiddenMessage = "403 Forbidden: Permission denied. Make sure the application's federated principal " +
		"(or the impersonated service account) has the Monitoring Viewer role on the default project."
)

// wifAppHealthErrorMessage describes a failed request in application mode. Token
// errors (IdP, STS, impersonation) surface as transport errors from the HTTP
// client, so without this the health check would only show a generic failure.
func wifAppHealthErrorMessage(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		// Drop the `Get "<url>":` prefix; the token error is the useful part.
		err = urlErr.Err
	}
	return fmt.Sprintf(wifAppTokenErrorMessage, err)
}

// resolveAuthenticationType maps the stored authenticationType and wifIdentityMode
// onto the auth type the backend switches on.
func resolveAuthenticationType(authType, wifMode string) string {
	if authType == workloadIdentityFederationAuthentication && wifMode == wifIdentityModeApplication {
		return workloadIdentityFederationAppAuthentication
	}
	return authType
}

// normalizeAudience turns a pool provider resource name into the audience STS
// expects. The editor documents the name as "projects/<n>/locations/...", while
// STS requires "//iam.<universe>/projects/<n>/locations/...". It also accepts the
// "https://iam.<universe>/projects/..." form, which is what GCP shows as the
// provider's default audience and is therefore easy to paste by mistake.
func normalizeAudience(provider, universe string) string {
	provider = strings.TrimSpace(provider)
	if provider == "" || strings.HasPrefix(provider, "//") {
		return provider
	}
	if rest, ok := strings.CutPrefix(provider, "https://"); ok {
		return "//" + rest
	}
	if universe == "" {
		universe = "googleapis.com"
	}
	return "//iam." + universe + "/" + strings.TrimPrefix(provider, "/")
}

// wifAppConfig is the configuration of the application-identity WIF mode.
type wifAppConfig struct {
	// Audience is the full resource name of the workload identity pool provider,
	// e.g. //iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/p/providers/prov
	Audience string
	// ServiceAccountEmail is optional; when set the federated token is used to
	// impersonate this service account.
	ServiceAccountEmail string
	IdpTokenURL         string
	IdpClientID         string
	IdpClientSecret     string
	// IdpScopes are requested from the IdP (required), e.g. "api://<app-id>/.default" for Entra ID.
	IdpScopes      []string
	UniverseDomain string

	// Endpoint overrides, used by tests only.
	stsURL           string
	impersonationURL string
}

func (c wifAppConfig) validate() error {
	var missing []string
	if c.Audience == "" {
		missing = append(missing, "workloadIdentityPoolProvider")
	}
	if c.IdpTokenURL == "" {
		missing = append(missing, "wifIdpTokenUrl")
	}
	if c.IdpClientID == "" {
		missing = append(missing, "wifIdpClientId")
	}
	if c.IdpClientSecret == "" {
		missing = append(missing, "secureJsonData."+wifClientSecretKey)
	}
	// Both supported IdPs reject client credentials requests without a scope:
	// Entra ID needs "api://<app-id>/.default", Okta a custom authorization server scope.
	if len(c.IdpScopes) == 0 {
		missing = append(missing, "wifIdpScopes")
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s requires %s to be configured", workloadIdentityFederationAppAuthentication, strings.Join(missing, ", "))
	}
	if u, err := url.Parse(c.IdpTokenURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("invalid wifIdpTokenUrl %q: must be an absolute http(s) URL", c.IdpTokenURL)
	}
	return nil
}

// idpSubjectTokenSupplier fetches the subject token for the STS exchange from
// the identity provider with the client credentials grant. The underlying
// token source caches the IdP token until shortly before it expires.
type idpSubjectTokenSupplier struct {
	source oauth2.TokenSource
}

func newIdpSubjectTokenSupplier(ctx context.Context, cfg wifAppConfig) *idpSubjectTokenSupplier {
	cc := clientcredentials.Config{
		ClientID:     cfg.IdpClientID,
		ClientSecret: cfg.IdpClientSecret,
		TokenURL:     cfg.IdpTokenURL,
		Scopes:       cfg.IdpScopes,
		// AuthStyleAutoDetect (the zero value) tries HTTP Basic first and falls back to
		// credentials in the body, then remembers what worked. IdPs enforce the
		// "token endpoint auth method" configured on the app (Okta apps are configured
		// for one of the two), so hard-coding one style would break some setups.
	}
	return &idpSubjectTokenSupplier{source: cc.TokenSource(ctx)}
}

// SubjectToken implements externalaccount.SubjectTokenSupplier.
func (s *idpSubjectTokenSupplier) SubjectToken(_ context.Context, _ externalaccount.SupplierOptions) (string, error) {
	tok, err := s.source.Token()
	if err != nil {
		return "", fmt.Errorf("fetching application token from identity provider: %w", err)
	}
	// Entra ID and Okta return the JWT as access_token, which is what STS expects.
	return tok.AccessToken, nil
}

// wifAppTokenProvider adapts an oauth2.TokenSource to tokenprovider.TokenProvider
// so the SDK's AuthMiddleware can be reused.
type wifAppTokenProvider struct {
	source oauth2.TokenSource
}

func (p *wifAppTokenProvider) GetAccessToken(_ context.Context) (string, error) {
	tok, err := p.source.Token()
	if err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

// newWIFAppMiddleware builds the auth middleware for one route. The returned
// token source is reused for every request, so IdP and STS tokens are cached
// and refreshed by oauth2/externalaccount.
func newWIFAppMiddleware(cfg wifAppConfig, scopes []string) (httpclient.Middleware, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	// The token sources outlive any single request, so they get their own context.
	// oauth2 and externalaccount take their HTTP client from it.
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{Timeout: wifHTTPTimeout})

	universe := cfg.UniverseDomain
	if universe == "" {
		universe = "googleapis.com"
	}

	eaCfg := externalaccount.Config{
		Audience:             cfg.Audience,
		SubjectTokenType:     jwtSubjectTokenType,
		TokenURL:             fmt.Sprintf(stsTokenPath, universe),
		SubjectTokenSupplier: newIdpSubjectTokenSupplier(ctx, cfg),
		UniverseDomain:       universe,
		// STS exchange scope. Google documents cloud-platform for it; IAM roles, not this
		// scope, limit what the federated identity can do.
		Scopes: []string{cloudPlatformScope},
	}
	if cfg.stsURL != "" {
		eaCfg.TokenURL = cfg.stsURL
	}
	if cfg.ServiceAccountEmail != "" {
		// With impersonation the library keeps cloud-platform for the STS exchange and
		// applies Scopes to the impersonated token instead.
		eaCfg.Scopes = scopes
		eaCfg.ServiceAccountImpersonationURL = fmt.Sprintf(impersonationURL, universe, cfg.ServiceAccountEmail)
		if cfg.impersonationURL != "" {
			eaCfg.ServiceAccountImpersonationURL = cfg.impersonationURL
		}
	}

	src, err := externalaccount.NewTokenSource(ctx, eaCfg)
	if err != nil {
		return nil, fmt.Errorf("creating workload identity federation token source: %w", err)
	}
	return tokenprovider.AuthMiddleware(&wifAppTokenProvider{source: src}), nil
}

// wifAppConfigErrorMiddleware fails every request with a configuration error.
// It is used instead of failing data source instance creation, which Grafana
// only reports as a generic "Plugin health check failed": this way CheckHealth
// can name the misconfigured field, and queries fail with the same cause.
func wifAppConfigErrorMiddleware(cfgErr error) httpclient.Middleware {
	// A Go error string (lowercase, no trailing period); CheckHealth shows the
	// user-facing wifAppConfigErrorMessage instead.
	err := backend.DownstreamError(fmt.Errorf("workload identity federation (application) is not configured correctly: %w", cfgErr))
	return httpclient.NamedMiddlewareFunc("wif-app-config-error", func(_ httpclient.Options, _ http.RoundTripper) http.RoundTripper {
		return httpclient.RoundTripperFunc(func(*http.Request) (*http.Response, error) {
			return nil, err
		})
	})
}
