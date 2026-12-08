package cloudmonitoring

import (
	"fmt"
	"net/http"

	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
)

const (
	cloudMonitor         = "cloudmonitoring"
	resourceManager      = "cloudresourcemanager"
	cloudMonitorScope    = "https://www.googleapis.com/auth/monitoring.read"
	resourceManagerScope = "https://www.googleapis.com/auth/cloudplatformprojects.readonly"
)

type routeInfo struct {
	method string
	url    string
	scopes []string
}

var routes = map[string]routeInfo{
	cloudMonitor: {
		method: "GET",
		url:    "https://monitoring.",
		scopes: []string{cloudMonitorScope},
	},
	resourceManager: {
		method: "GET",
		url:    "https://cloudresourcemanager.",
		scopes: []string{resourceManagerScope},
	},
}

func getMiddleware(model *datasourceInfo, routePath string) (httpclient.Middleware, error) {
	// Token-forwarding auth types (Forward OAuth Identity, Workload Identity
	// Federation) carry an Authorization header set by Grafana, so there's no
	// token provider middleware to add.
	if isTokenForwardingAuth(model.authenticationType) {
		return nil, nil
	}

	if model.authenticationType == workloadIdentityFederationAppAuthentication {
		m, err := newWIFAppMiddleware(model.wifApp, routes[routePath].scopes)
		if err != nil {
			// Don't fail instance creation: CheckHealth reports the problem by name,
			// and queries fail with the same error.
			return wifAppConfigErrorMiddleware(err), nil
		}
		return m, nil
	}

	providerConfig := tokenprovider.Config{
		RoutePath:         routePath,
		RouteMethod:       routes[routePath].method,
		DataSourceID:      model.id,
		DataSourceUpdated: model.updated,
		Scopes:            routes[routePath].scopes,
	}

	var provider tokenprovider.TokenProvider
	switch model.authenticationType {
	case gceAuthentication:
		if model.usingImpersonation {
			providerConfig.TargetPrincipal = model.serviceAccountToImpersonate
			provider = tokenprovider.NewImpersonatedGceAccessTokenProvider(providerConfig)
		} else {
			provider = tokenprovider.NewGceAccessTokenProvider(providerConfig)
		}
	case jwtAuthentication:
		providerConfig.JwtTokenConfig = &tokenprovider.JwtTokenConfig{
			Email:      model.clientEmail,
			URI:        model.tokenUri,
			PrivateKey: []byte(model.privateKey),
		}
		if model.usingImpersonation {
			providerConfig.TargetPrincipal = model.serviceAccountToImpersonate
			provider = tokenprovider.NewImpersonatedJwtAccessTokenProvider(providerConfig)
		} else {
			provider = tokenprovider.NewJwtAccessTokenProvider(providerConfig)
		}
	}

	return tokenprovider.AuthMiddleware(provider), nil
}

func buildURL(route string, universeDomain string) string {
	if universeDomain == "" {
		universeDomain = "googleapis.com"
	}
	return routes[route].url + universeDomain
}

func newHTTPClient(model *datasourceInfo, opts httpclient.Options, clientProvider *httpclient.Provider, route string) (*http.Client, error) {
	if model.authenticationType == workloadIdentityFederationAuthentication && model.workloadIdentityPoolProvider == "" {
		return nil, fmt.Errorf("workloadIdentityFederation requires workloadIdentityPoolProvider to be configured")
	}

	m, err := getMiddleware(model, route)
	if err != nil {
		return nil, err
	}

	if m != nil {
		opts.Middlewares = append(opts.Middlewares, m)
	}
	return clientProvider.New(opts)
}
