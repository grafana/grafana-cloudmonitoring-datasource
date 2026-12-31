package cloudmonitoring

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-google-sdk-go/pkg/utils"
	"github.com/huandu/xstrings"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/grafana/grafana-plugin-sdk-go/backend/instancemgmt"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"github.com/grafana/grafana-plugin-sdk-go/backend/resource/httpadapter"
	"github.com/grafana/grafana-plugin-sdk-go/data"

	"github.com/grafana/grafana-cloudmonitoring-datasource/pkg/cloudmonitoring/kinds/dataquery"
)

var (
	legendKeyFormat             = regexp.MustCompile(`\{\{\s*(.+?)\s*\}\}`)
	metricNameFormat            = regexp.MustCompile(`([\w\d_]+)\.(googleapis\.com|io)/(.+)`)
	wildcardRegexRe             = regexp.MustCompile(`[-\/^$+?.()|[\]{}]`)
	cloudMonitoringUnitMappings = map[string]string{
		"bit":     "bits",
		"By":      "bytes",
		"s":       "s",
		"min":     "m",
		"h":       "h",
		"d":       "d",
		"us":      "µs",
		"ms":      "ms",
		"ns":      "ns",
		"%":       "percent",
		"percent": "percent",
		"MiBy":    "mbytes",
		"By/s":    "Bps",
		"GBy":     "decgbytes",
	}
)

const (
	gceAuthentication                        = "gce"
	jwtAuthentication                        = "jwt"
	forwardOAuthIdentityAuthentication       = "forwardOAuthIdentity"
	workloadIdentityFederationAuthentication = "workloadIdentityFederation"
	annotationQueryType                      = dataquery.QueryTypeANNOTATION
	timeSeriesListQueryType                  = dataquery.QueryTypeTIMESERIESLIST
	timeSeriesQueryQueryType                 = dataquery.QueryTypeTIMESERIESQUERY
	sloQueryType                             = dataquery.QueryTypeSLO
	promQLQueryType                          = dataquery.QueryTypePROMQL
	crossSeriesReducerDefault                = "REDUCE_NONE"
	perSeriesAlignerDefault                  = "ALIGN_MEAN"
)

const fromAlertHeaderName = "FromAlert"

const (
	forwardOAuthIdentityMissingDefaultProjectMessage = "Default project is required when using OAuth passthrough or Workload Identity Federation authentication."
	forwardOAuthIdentityUnauthorizedMessage          = "401 Unauthorized: Usage of this data source requires you to be authenticated via Google OAuth. If you are signed in via Google, your session token may have expired — sign out and back in to refresh it."
	forwardOAuthIdentityForbiddenMessage             = "403 Forbidden: Permission denied. Make sure the https://www.googleapis.com/auth/monitoring.read scope is configured in Grafana's Google OAuth settings, and that the signed-in user has the Monitoring Viewer role on the default project."
	forwardOAuthIdentityAlertingNotSupportedMessage  = "alerting queries are not supported with the Forward OAuth Identity authentication type; use Google JWT File or GCE Default Service Account for data sources used by alerting rules"
)

const (
	workloadIdentityFederationUnauthorizedMessage         = "401 Unauthorized: The Workload Identity Federation token was rejected. Verify the workload identity pool provider is configured correctly and the federated identity is still valid."
	workloadIdentityFederationForbiddenMessage            = "403 Forbidden: Permission denied. Make sure the Workload Identity Federation principal (or the impersonated service account) has the Monitoring Viewer role on the default project."
	workloadIdentityFederationAlertingNotSupportedMessage = "alerting queries are not supported with the Workload Identity Federation authentication type; use Google JWT File or GCE Default Service Account for data sources used by alerting rules"
)

// isTokenForwardingAuth reports whether the authentication type relies on
// Grafana forwarding an externally-issued bearer token (set by Grafana Cloud's
// auth middleware) instead of the plugin managing its own credentials. Both
// Forward OAuth Identity and Workload Identity Federation work this way.
func isTokenForwardingAuth(authType string) bool {
	return authType == forwardOAuthIdentityAuthentication || authType == workloadIdentityFederationAuthentication
}

func NewDatasource(ctx context.Context, settings backend.DataSourceInstanceSettings) (instancemgmt.Instance, error) {
	hcp := httpclient.NewProvider()
	info, err := newDatasourceInfo(*hcp, ctx, settings)
	if err != nil {
		return nil, err
	}

	ds := &DataSource{
		httpClientProvider: *hcp,
		info:               info,
		logger:             backend.NewLoggerWith("logger", "tsdb.cloudmonitoring"),

		gceDefaultProjectGetter: utils.GCEDefaultProject,
	}

	ds.resourceHandler = httpadapter.New(ds.newResourceMux())

	return ds, nil
}

func (ds *DataSource) CallResource(ctx context.Context, req *backend.CallResourceRequest, sender backend.CallResourceResponseSender) error {
	return ds.resourceHandler.CallResource(ctx, req, sender)
}

func (ds *DataSource) CheckHealth(ctx context.Context, req *backend.CheckHealthRequest) (*backend.CheckHealthResult, error) {
	defaultProject, err := ds.getDefaultProject(ctx, *ds.info)
	if err != nil {
		return &backend.CheckHealthResult{
			Status:  backend.HealthStatusError,
			Message: err.Error(),
		}, nil
	}

	if ds.info.authenticationType == workloadIdentityFederationAppAuthentication {
		if err := ds.info.wifApp.Validate(); err != nil {
			return &backend.CheckHealthResult{
				Status:  backend.HealthStatusError,
				Message: tokenprovider.WIFAppConfigErrorMessage(err),
			}, nil
		}
	}

	if (ds.info.oauthPassThru || ds.info.authenticationType == workloadIdentityFederationAppAuthentication) && defaultProject == "" {
		return &backend.CheckHealthResult{
			Status:  backend.HealthStatusError,
			Message: forwardOAuthIdentityMissingDefaultProjectMessage,
		}, nil
	}

	url := fmt.Sprintf("%s/v3/projects/%s/metricDescriptors", ds.info.services[cloudMonitor].url, defaultProject)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	res, err := ds.info.services[cloudMonitor].client.Do(request)
	if err != nil {
		if ds.info.authenticationType == workloadIdentityFederationAppAuthentication {
			return &backend.CheckHealthResult{
				Status:  backend.HealthStatusError,
				Message: wifAppHealthErrorMessage(err),
			}, nil
		}
		return nil, err
	}
	defer func() {
		if err := res.Body.Close(); err != nil {
			ds.logger.Warn("Failed to close response body", "err", err)
		}
	}()

	status := backend.HealthStatusOk
	message := "Successfully queried the Google Cloud Monitoring API."
	if res.StatusCode != 200 {
		status = backend.HealthStatusError
		message = res.Status
		if ds.info.oauthPassThru {
			isWIF := ds.info.authenticationType == workloadIdentityFederationAuthentication
			switch res.StatusCode {
			case http.StatusUnauthorized:
				if isWIF {
					message = workloadIdentityFederationUnauthorizedMessage
				} else {
					message = forwardOAuthIdentityUnauthorizedMessage
				}
			case http.StatusForbidden:
				if isWIF {
					message = workloadIdentityFederationForbiddenMessage
				} else {
					message = forwardOAuthIdentityForbiddenMessage
				}
			}
		} else if ds.info.authenticationType == workloadIdentityFederationAppAuthentication {
			switch res.StatusCode {
			case http.StatusUnauthorized:
				message = wifAppUnauthorizedMessage
			case http.StatusForbidden:
				message = wifAppForbiddenMessage
			}
		}
	}
	return &backend.CheckHealthResult{
		Status:  status,
		Message: message,
	}, nil
}

type DataSource struct {
	httpClientProvider httpclient.Provider
	info               *datasourceInfo
	logger             log.Logger

	resourceHandler backend.CallResourceHandler

	// mocked in tests
	gceDefaultProjectGetter func(ctx context.Context, scope string) (string, error)
}

type datasourceInfo struct {
	id                          int64
	updated                     time.Time
	url                         string
	authenticationType          string
	defaultProject              string
	clientEmail                 string
	tokenUri                    string
	universeDomain              string
	services                    map[string]datasourceService
	privateKey                  string
	usingImpersonation          bool
	serviceAccountToImpersonate string
	oauthPassThru               bool
	// Workload Identity Federation fields (read by Grafana Cloud's auth middleware)
	workloadIdentityPoolProvider string
	wifServiceAccountEmail       string
	// Application-identity WIF (plugin-side token exchange)
	wifApp tokenprovider.WIFAppConfig
}

// DatasourceJSONData is the typed jsonData of the data source. Its json tags must stay in sync
// with pkg/schema/dsconfig.json; the conformance test in pkg/schema enforces this.
type DatasourceJSONData struct {
	AuthenticationType          string `json:"authenticationType"`
	DefaultProject              string `json:"defaultProject"`
	ClientEmail                 string `json:"clientEmail"`
	TokenURI                    string `json:"tokenUri"`
	UniverseDomain              string `json:"universeDomain"`
	UsingImpersonation          bool   `json:"usingImpersonation"`
	ServiceAccountToImpersonate string `json:"serviceAccountToImpersonate"`
	OAuthPassThru               bool   `json:"oauthPassThru"`
	// Not read by this backend: Grafana core applies it when building the HTTP client.
	EnableSecureSocksProxy bool `json:"enableSecureSocksProxy"`
	// Workload Identity Federation fields (read by Grafana Cloud's auth middleware)
	WorkloadIdentityPoolProvider string `json:"workloadIdentityPoolProvider"`
	WifServiceAccountEmail       string `json:"wifServiceAccountEmail"`
	// Application-identity WIF (wifIdentityMode "application", or authenticationType
	// "workloadIdentityFederationApp"): the plugin fetches the IdP token with the
	// client credentials grant. The client secret is stored in secureJsonData.wifIdpClientSecret.
	WifIdentityMode string   `json:"wifIdentityMode"`
	WifIdpTokenURL  string   `json:"wifIdpTokenUrl"`
	WifIdpClientID  string   `json:"wifIdpClientId"`
	WifIdpScopes    []string `json:"wifIdpScopes"`
	// Not read by this backend directly: grafana-google-sdk-go reads it (utils.GetPrivateKey).
	// Kept because it is part of the google_sdk_settings pack and the schema test requires a match.
	PrivateKeyPath string `json:"privateKeyPath"`
}

type datasourceService struct {
	url    string
	client *http.Client
}

func newDatasourceInfo(httpClientProvider httpclient.Provider, ctx context.Context, settings backend.DataSourceInstanceSettings) (*datasourceInfo, error) {
	var jsonData DatasourceJSONData
	err := json.Unmarshal(settings.JSONData, &jsonData)
	if err != nil {
		return nil, fmt.Errorf("error reading settings: %w", err)
	}

	if jsonData.AuthenticationType == "" {
		jsonData.AuthenticationType = jwtAuthentication
	}
	jsonData.AuthenticationType = resolveAuthenticationType(jsonData.AuthenticationType, jsonData.WifIdentityMode)
	if jsonData.AuthenticationType == workloadIdentityFederationAppAuthentication {
		// The editor sets oauthPassThru for every WIF data source, but application
		// identity does not forward the caller's token.
		jsonData.OAuthPassThru = false
	}

	dsInfo := &datasourceInfo{
		id:                           settings.ID,
		updated:                      settings.Updated,
		url:                          settings.URL,
		authenticationType:           jsonData.AuthenticationType,
		defaultProject:               jsonData.DefaultProject,
		clientEmail:                  jsonData.ClientEmail,
		tokenUri:                     jsonData.TokenURI,
		universeDomain:               jsonData.UniverseDomain,
		usingImpersonation:           jsonData.UsingImpersonation,
		serviceAccountToImpersonate:  jsonData.ServiceAccountToImpersonate,
		oauthPassThru:                jsonData.OAuthPassThru,
		workloadIdentityPoolProvider: jsonData.WorkloadIdentityPoolProvider,
		wifServiceAccountEmail:       jsonData.WifServiceAccountEmail,
		services:                     map[string]datasourceService{},
	}

	if jsonData.AuthenticationType == workloadIdentityFederationAppAuthentication {
		dsInfo.wifApp = tokenprovider.WIFAppConfig{
			PoolProvider:        jsonData.WorkloadIdentityPoolProvider,
			ServiceAccountEmail: jsonData.WifServiceAccountEmail,
			IdpTokenURL:         jsonData.WifIdpTokenURL,
			IdpClientID:         jsonData.WifIdpClientID,
			IdpClientSecret:     settings.DecryptedSecureJSONData[tokenprovider.WIFAppClientSecretKey],
			IdpScopes:           jsonData.WifIdpScopes,
			UniverseDomain:      jsonData.UniverseDomain,
		}
	}

	dsInfo.privateKey, err = utils.GetPrivateKey(&settings)
	if err != nil {
		return nil, err
	}

	opts, err := settings.HTTPClientOptions(ctx)
	if err != nil {
		return nil, err
	}

	if isTokenForwardingAuth(jsonData.AuthenticationType) {
		opts.ForwardHTTPHeaders = true
	}

	for name := range routes {
		client, err := newHTTPClient(dsInfo, opts, &httpClientProvider, name)
		if err != nil {
			return nil, err
		}
		dsInfo.services[name] = datasourceService{
			url:    buildURL(name, dsInfo.universeDomain),
			client: client,
		}
	}

	return dsInfo, nil
}

func migrateMetricTypeFilter(metricTypeFilter string, prevFilters any) []string {
	metricTypeFilterArray := []string{"metric.type", "=", metricTypeFilter}
	if prevFilters != nil {
		filtersIface := prevFilters.([]any)
		filters := make([]string, 0, len(filtersIface))
		for _, f := range filtersIface {
			filters = append(filters, f.(string))
		}
		metricTypeFilterArray = append([]string{"AND"}, metricTypeFilterArray...)
		return append(filters, metricTypeFilterArray...)
	}
	return metricTypeFilterArray
}

func migrateRequest(req *backend.QueryDataRequest) error {
	for i, q := range req.Queries {
		var rawQuery map[string]any
		err := json.Unmarshal(q.JSON, &rawQuery)
		if err != nil {
			return err
		}

		if rawQuery["metricQuery"] == nil &&
			rawQuery["timeSeriesQuery"] == nil &&
			rawQuery["timeSeriesList"] == nil &&
			rawQuery["sloQuery"] == nil &&
			rawQuery["promQLQuery"] == nil {
			// migrate legacy query
			var mq dataquery.TimeSeriesList
			err = json.Unmarshal(q.JSON, &mq)
			if err != nil {
				return backend.DownstreamError(fmt.Errorf("could not unmarshal legacy CloudMonitoring query: %w", err))
			}
			q.QueryType = string(dataquery.QueryTypeTIMESERIESLIST)
			gq := grafanaQuery{
				TimeSeriesList: &mq,
			}
			if rawQuery["aliasBy"] != nil {
				gq.AliasBy = rawQuery["aliasBy"].(string)
			}
			if rawQuery["metricType"] != nil {
				// metricType should be a filter
				gq.TimeSeriesList.Filters = migrateMetricTypeFilter(rawQuery["metricType"].(string), rawQuery["filters"])
			}

			b, err := json.Marshal(gq)
			if err != nil {
				return err
			}
			q.JSON = b
		}

		// Migrate type to queryType, which is only used for annotations
		if rawQuery["type"] != nil && rawQuery["type"].(string) == "annotationQuery" {
			q.QueryType = string(dataquery.QueryTypeANNOTATION)
		}
		if rawQuery["queryType"] != nil {
			q.QueryType = rawQuery["queryType"].(string)
		}

		// Metric query was divided between timeSeriesList and timeSeriesQuery API calls
		if rawQuery["metricQuery"] != nil && q.QueryType == "metrics" {
			metricQuery := rawQuery["metricQuery"].(map[string]any)

			if metricQuery["editorMode"] != nil && toString(metricQuery["editorMode"]) == "mql" {
				rawQuery["timeSeriesQuery"] = &dataquery.TimeSeriesQuery{
					ProjectName: toString(metricQuery["projectName"]),
					Query:       toString(metricQuery["query"]),
					GraphPeriod: toString(metricQuery["graphPeriod"]),
				}
				q.QueryType = string(dataquery.QueryTypeTIMESERIESQUERY)
			} else {
				tslb, err := json.Marshal(metricQuery)
				if err != nil {
					return err
				}
				tsl := &dataquery.TimeSeriesList{}
				err = json.Unmarshal(tslb, tsl)
				if err != nil {
					return backend.DownstreamError(fmt.Errorf("could not unmarshal metric query: %w", err))
				}
				if metricQuery["metricType"] != nil {
					// metricType should be a filter
					tsl.Filters = migrateMetricTypeFilter(metricQuery["metricType"].(string), metricQuery["filters"])
				}
				rawQuery["timeSeriesList"] = tsl
				q.QueryType = string(dataquery.QueryTypeTIMESERIESLIST)
			}
			// AliasBy is now a top level property
			if metricQuery["aliasBy"] != nil {
				rawQuery["aliasBy"] = metricQuery["aliasBy"]
			}
			b, err := json.Marshal(rawQuery)
			if err != nil {
				return err
			}
			q.JSON = b
		}

		if rawQuery["sloQuery"] != nil && q.QueryType == string(dataquery.QueryTypeSLO) {
			sloQuery := rawQuery["sloQuery"].(map[string]any)
			// AliasBy is now a top level property
			if sloQuery["aliasBy"] != nil {
				rawQuery["aliasBy"] = sloQuery["aliasBy"]
				b, err := json.Marshal(rawQuery)
				if err != nil {
					return err
				}
				q.JSON = b
			}
		}

		req.Queries[i] = q
	}

	return nil
}

// QueryData takes in the frontend queries, parses them into the CloudMonitoring query format
// executes the queries against the CloudMonitoring API and parses the response into data frames
func (ds *DataSource) QueryData(ctx context.Context, req *backend.QueryDataRequest) (*backend.QueryDataResponse, error) {
	logger := ds.logger.FromContext(ctx)
	if len(req.Queries) == 0 {
		return nil, fmt.Errorf("query contains no queries")
	}

	err := migrateRequest(req)
	if err != nil {
		return nil, err
	}

	// Token-forwarding auth (Forward OAuth Identity, Workload Identity Federation)
	// requires a signed-in user to source the bearer token from. Alert rule
	// evaluations run without a user context, so fail fast with a clear message
	// rather than letting the request reach GCM with no Authorization header.
	if ds.info.oauthPassThru && req.Headers[fromAlertHeaderName] == "true" {
		message := forwardOAuthIdentityAlertingNotSupportedMessage
		if ds.info.authenticationType == workloadIdentityFederationAuthentication {
			message = workloadIdentityFederationAlertingNotSupportedMessage
		}
		return nil, backend.DownstreamError(errors.New(message))
	}

	queries, err := ds.buildQueryExecutors(logger, req)
	if err != nil {
		return nil, err
	}

	switch req.Queries[0].QueryType {
	case string(dataquery.QueryTypeANNOTATION):
		return ds.executeAnnotationQuery(ctx, req, *ds.info, queries, logger)
	default:
		return ds.executeTimeSeriesQuery(ctx, req, *ds.info, queries, logger)
	}
}

func (ds *DataSource) executeTimeSeriesQuery(ctx context.Context, req *backend.QueryDataRequest, dsInfo datasourceInfo, queries []cloudMonitoringQueryExecutor, logger log.Logger) (
	*backend.QueryDataResponse, error) {
	resp := backend.NewQueryDataResponse()
	for _, queryExecutor := range queries {
		dr, queryRes, executedQueryString, err := queryExecutor.run(ctx, req, ds, dsInfo, logger)
		if err != nil {
			resp.Responses[queryExecutor.getRefID()] = backend.ErrorResponseWithErrorSource(err)
			return resp, err
		}
		err = queryExecutor.parseResponse(dr, queryRes, executedQueryString, logger)
		if err != nil {
			dr.Error = err
			// If the error is a downstream error, set the error source
			if backend.IsDownstreamError(err) {
				dr.ErrorSource = backend.ErrorSourceDownstream
			}
		}

		resp.Responses[queryExecutor.getRefID()] = *dr
	}

	return resp, nil
}

func queryModel(query backend.DataQuery) (grafanaQuery, error) {
	var q grafanaQuery
	err := json.Unmarshal(query.JSON, &q)
	if err != nil {
		return grafanaQuery{}, backend.DownstreamError(fmt.Errorf("could not unmarshal CloudMonitoringQuery json: %w", err))
	}
	return q, nil
}

func (ds *DataSource) buildQueryExecutors(logger log.Logger, req *backend.QueryDataRequest) ([]cloudMonitoringQueryExecutor, error) {
	cloudMonitoringQueryExecutors := make([]cloudMonitoringQueryExecutor, 0, len(req.Queries))

	for index, query := range req.Queries {
		startTime := req.Queries[index].TimeRange.From
		endTime := req.Queries[index].TimeRange.To
		durationSeconds := int(endTime.Sub(startTime).Seconds())
		q, err := queryModel(query)
		if err != nil {
			return nil, err
		}

		var queryInterface cloudMonitoringQueryExecutor
		switch query.QueryType {
		case string(dataquery.QueryTypeTIMESERIESLIST), string(dataquery.QueryTypeANNOTATION):
			cmtsf := &cloudMonitoringTimeSeriesList{
				refID:     query.RefID,
				aliasBy:   q.AliasBy,
				timeRange: req.Queries[index].TimeRange,
			}
			if q.TimeSeriesList.View == nil || *q.TimeSeriesList.View == "" {
				fullString := "FULL"
				q.TimeSeriesList.View = &fullString
			}
			cmtsf.parameters = q.TimeSeriesList
			cmtsf.setParams(startTime, endTime, durationSeconds, query.Interval.Milliseconds())
			queryInterface = cmtsf
		case string(dataquery.QueryTypeTIMESERIESQUERY):
			queryInterface = &cloudMonitoringTimeSeriesQuery{
				refID:      query.RefID,
				aliasBy:    q.AliasBy,
				parameters: q.TimeSeriesQuery,
				IntervalMS: query.Interval.Milliseconds(),
				timeRange:  req.Queries[index].TimeRange,
				logger:     logger,
			}
		case string(dataquery.QueryTypeSLO):
			cmslo := &cloudMonitoringSLO{
				refID:      query.RefID,
				aliasBy:    q.AliasBy,
				parameters: q.SloQuery,
				timeRange:  req.Queries[index].TimeRange,
			}
			cmslo.setParams(startTime, endTime, durationSeconds, query.Interval.Milliseconds())
			queryInterface = cmslo
		case string(dataquery.QueryTypePROMQL):
			cmp := &cloudMonitoringProm{
				refID:      query.RefID,
				aliasBy:    q.AliasBy,
				parameters: q.PromQLQuery,
				timeRange:  req.Queries[index].TimeRange,
				logger:     logger,
			}
			queryInterface = cmp
		default:
			return nil, backend.DownstreamError(fmt.Errorf("unrecognized query type %q", query.QueryType))
		}

		cloudMonitoringQueryExecutors = append(cloudMonitoringQueryExecutors, queryInterface)
	}

	return cloudMonitoringQueryExecutors, nil
}

func interpolateFilterWildcards(value string) string {
	matches := strings.Count(value, "*")
	switch {
	case matches == 2 && strings.HasSuffix(value, "*") && strings.HasPrefix(value, "*"):
		value = strings.ReplaceAll(value, "*", "")
		value = fmt.Sprintf(`has_substring("%s")`, value)
	case matches == 1 && strings.HasPrefix(value, "*"):
		value = strings.Replace(value, "*", "", 1)
		value = fmt.Sprintf(`ends_with("%s")`, value)
	case matches == 1 && strings.HasSuffix(value, "*"):
		value = xstrings.Reverse(strings.Replace(xstrings.Reverse(value), "*", "", 1))
		value = fmt.Sprintf(`starts_with("%s")`, value)
	case matches != 0:
		value = string(wildcardRegexRe.ReplaceAllFunc([]byte(value), func(in []byte) []byte {
			return []byte(strings.Replace(string(in), string(in), `\\`+string(in), 1))
		}))
		value = strings.ReplaceAll(value, "*", ".*")
		value = strings.ReplaceAll(value, `"`, `\\"`)
		value = fmt.Sprintf(`monitoring.regex.full_match("^%s$")`, value)
	}

	return value
}

func calculateAlignmentPeriod(alignmentPeriod string, intervalMs int64, durationSeconds int) string {
	if alignmentPeriod == "grafana-auto" || alignmentPeriod == "" {
		alignmentPeriodValue := int(math.Max(float64(intervalMs)/1000, 60.0))
		alignmentPeriod = "+" + strconv.Itoa(alignmentPeriodValue) + "s"
	}

	if alignmentPeriod == "cloud-monitoring-auto" || alignmentPeriod == "stackdriver-auto" { // legacy
		alignmentPeriodValue := int(math.Max(float64(durationSeconds), 60.0))
		switch {
		case alignmentPeriodValue < 60*60*23:
			alignmentPeriod = "+60s"
		case alignmentPeriodValue < 60*60*24*6:
			alignmentPeriod = "+300s"
		default:
			alignmentPeriod = "+3600s"
		}
	}

	return alignmentPeriod
}

func formatLegendKeys(metricType string, defaultMetricName string, labels map[string]string,
	additionalLabels map[string]string, query cloudMonitoringQueryExecutor) string {
	if query.getAliasBy() == "" {
		if defaultMetricName != "" {
			return defaultMetricName
		}

		return metricType
	}

	result := legendKeyFormat.ReplaceAllFunc([]byte(query.getAliasBy()), func(in []byte) []byte {
		metaPartName := strings.Replace(string(in), "{{", "", 1)
		metaPartName = strings.Replace(metaPartName, "}}", "", 1)
		metaPartName = strings.TrimSpace(metaPartName)

		if metaPartName == "metric.type" {
			return []byte(metricType)
		}

		metricPart := replaceWithMetricPart(metaPartName, metricType)

		if metricPart != nil {
			return metricPart
		}

		if val, exists := labels[metaPartName]; exists {
			return []byte(val)
		}

		if val, exists := additionalLabels[metaPartName]; exists {
			return []byte(val)
		}

		if query.getParameter(metaPartName) != "" {
			return []byte(query.getParameter(metaPartName))
		}

		return in
	})

	return string(result)
}

func replaceWithMetricPart(metaPartName string, metricType string) []byte {
	// https://cloud.google.com/monitoring/api/v3/metrics-details#label_names
	shortMatches := metricNameFormat.FindStringSubmatch(metricType)

	if metaPartName == "metric.name" {
		if len(shortMatches) > 2 {
			return []byte(shortMatches[3])
		}
	}

	if metaPartName == "metric.service" {
		if len(shortMatches) > 0 {
			return []byte(shortMatches[1])
		}
	}

	return nil
}

func calcBucketBound(bucketOptions cloudMonitoringBucketOptions, n int) string {
	bucketBound := "0"
	if n == 0 {
		return bucketBound
	}

	switch {
	case bucketOptions.LinearBuckets != nil:
		bucketBound = strconv.FormatFloat(bucketOptions.LinearBuckets.Offset+(bucketOptions.LinearBuckets.Width*float64(n-1)), 'f', 2, 64)
	case bucketOptions.ExponentialBuckets != nil:
		bucketBound = strconv.FormatInt(int64(bucketOptions.ExponentialBuckets.Scale*math.Pow(bucketOptions.ExponentialBuckets.GrowthFactor, float64(n-1))), 10)
	case bucketOptions.ExplicitBuckets != nil:
		if n < len(bucketOptions.ExplicitBuckets.Bounds) {
			bucketBound = fmt.Sprintf("%g", bucketOptions.ExplicitBuckets.Bounds[n])
		} else {
			lastBound := bucketOptions.ExplicitBuckets.Bounds[len(bucketOptions.ExplicitBuckets.Bounds)-1]
			bucketBound = fmt.Sprintf("%g+", lastBound)
		}
	}
	return bucketBound
}

func (ds *DataSource) ensureProject(ctx context.Context, dsInfo datasourceInfo, projectName string) (string, error) {
	if projectName != "" {
		return projectName, nil
	}
	return ds.getDefaultProject(ctx, dsInfo)
}

func (ds *DataSource) getDefaultProject(ctx context.Context, dsInfo datasourceInfo) (string, error) {
	if dsInfo.authenticationType == gceAuthentication && dsInfo.defaultProject == "" {
		project, err := ds.gceDefaultProjectGetter(ctx, cloudMonitorScope)
		if err != nil {
			return project, backend.DownstreamError(err)
		}
		return project, nil
	}
	return dsInfo.defaultProject, nil
}

func unmarshalResponse(res *http.Response, logger log.Logger) (cloudMonitoringResponse, error) {
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return cloudMonitoringResponse{}, err
	}

	defer func() {
		if err := res.Body.Close(); err != nil {
			logger.Warn("Failed to close response body", "err", err)
		}
	}()

	if res.StatusCode/100 != 2 {
		logger.Error("Request failed", "status", res.Status, "body", string(body), "statusSource", backend.ErrorSourceDownstream)
		statusErr := fmt.Errorf("query failed: %s", string(body))
		if backend.ErrorSourceFromHTTPStatus(res.StatusCode) == backend.ErrorSourceDownstream {
			return cloudMonitoringResponse{}, backend.DownstreamError(statusErr)
		}
		return cloudMonitoringResponse{}, backend.PluginError(statusErr)
	}

	var data cloudMonitoringResponse
	err = json.Unmarshal(body, &data)
	if err != nil {
		logger.Error("Failed to unmarshal CloudMonitoring response", "error", err, "status", res.Status, "body", string(body), "statusSource", backend.ErrorSourceDownstream)
		return cloudMonitoringResponse{}, fmt.Errorf("failed to unmarshal query response: %w", err)
	}

	return data, nil
}

func addConfigData(frames data.Frames, dl string, unit string, period string, logger log.Logger) data.Frames {
	for i := range frames {
		if frames[i].Fields[1].Config == nil {
			frames[i].Fields[1].Config = &data.FieldConfig{}
		}
		if len(dl) > 0 {
			deepLink := data.DataLink{
				Title:       "View in Metrics Explorer",
				TargetBlank: true,
				URL:         dl,
			}
			frames[i].Fields[1].Config.Links = append(frames[i].Fields[1].Config.Links, deepLink)
		}
		if len(unit) > 0 {
			if val, ok := cloudMonitoringUnitMappings[unit]; ok {
				frames[i].Fields[1].Config.Unit = val
			}
		}
		if frames[i].Fields[0].Config == nil {
			frames[i].Fields[0].Config = &data.FieldConfig{}
		}
		if period != "" {
			err := addInterval(period, frames[i].Fields[0])
			if err != nil {
				logger.Error("Failed to add interval: %s", err, "statusSource", backend.ErrorSourceDownstream)
			}
		}
	}
	return frames
}
