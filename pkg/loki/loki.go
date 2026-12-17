package loki

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	neturl "net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/grafana/dskit/concurrency"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/grafana/grafana-plugin-sdk-go/backend/instancemgmt"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"github.com/grafana/grafana-plugin-sdk-go/backend/tracing"
	"github.com/grafana/grafana-plugin-sdk-go/config"
	"github.com/grafana/grafana-plugin-sdk-go/data"

	scope "github.com/grafana/grafana/apps/scope/pkg/apis/scope/v0alpha1"

	"github.com/grafana/grafana-loki-datasource/pkg/loki/kinds/dataquery"
)

const (
	flagLokiLogsDataplane              = "lokiLogsDataplane"
	flagLokiRunQueriesInParallel       = "lokiRunQueriesInParallel"
	flagLogQLScope                     = "logQLScope"
	flagLokiExperimentalStreaming      = "lokiExperimentalStreaming"
	flagLokiLogsVolumeBoundaryCoverage = "lokiLogsVolumeBoundaryCoverage"
	fromAlertHeaderName                = "FromAlert"
)

type DataSource struct {
	info   *datasourceInfo
	tracer trace.Tracer
	logger log.Logger
}

var (
	_ backend.QueryDataHandler    = (*DataSource)(nil)
	_ backend.StreamHandler       = (*DataSource)(nil)
	_ backend.CallResourceHandler = (*DataSource)(nil)
)

func NewDatasource(ctx context.Context, settings backend.DataSourceInstanceSettings) (instancemgmt.Instance, error) {
	tracer := tracing.DefaultTracer()
	logger := backend.NewLoggerWith("logger", "tsdb.loki")

	opts, err := settings.HTTPClientOptions(ctx)
	if err != nil {
		return nil, backend.DownstreamError(fmt.Errorf("error reading settings: %w", err))
	}
	opts.ForwardHTTPHeaders = true

	httpClientProvider := httpclient.NewProvider()
	client, err := httpClientProvider.New(opts)
	if err != nil {
		return nil, backend.DownstreamError(fmt.Errorf("error creating http client: %w", err))
	}

	return &DataSource{
		info: &datasourceInfo{
			HTTPClient: client,
			URL:        settings.URL,
			MaxLines:   parseMaxLines(settings.JSONData),
			streams:    make(map[string]data.FrameJSONCache),
		},
		tracer: tracer,
		logger: logger,
	}, nil
}

var (
	legendFormat = regexp.MustCompile(`\{\{\s*(.+?)\s*\}\}`)

	stagePrepareRequest  = "prepareRequest"
	stageDatabaseRequest = "databaseRequest"
	stageParseResponse   = "parseResponse"
)

// defaultMaxLines is the line limit when the data source sets none.
// It matches DEFAULT_MAX_LINES in the frontend.
const defaultMaxLines = 1000

// parseMaxLines reads the data source line limit from jsonData.maxLines.
// The config UI saves it as a string; provisioning can save a number.
// A missing, invalid, or non-positive value gives defaultMaxLines.
func parseMaxLines(jsonData json.RawMessage) int {
	var settings struct {
		MaxLines json.RawMessage `json:"maxLines"`
	}
	if err := json.Unmarshal(jsonData, &settings); err != nil {
		return defaultMaxLines
	}
	n, err := strconv.Atoi(strings.TrimSpace(strings.Trim(string(settings.MaxLines), `"`)))
	if err != nil || n <= 0 {
		return defaultMaxLines
	}
	return n
}

type datasourceInfo struct {
	HTTPClient *http.Client
	URL        string
	// MaxLines is the data source line limit, used when a query sets none.
	MaxLines int

	// open streams
	streams   map[string]data.FrameJSONCache
	streamsMu sync.RWMutex
}

type QueryJSONModel struct {
	dataquery.LokiDataQuery
	Direction           *string             `json:"direction,omitempty"`
	SupportingQueryType *string             `json:"supportingQueryType"`
	Scopes              []scope.ScopeFilter `json:"scopes"`
	// StartNs and EndNs are optional Unix timestamps in nanoseconds, as decimal
	// strings. When set they replace the corresponding request time-range bound.
	// Absent or empty values keep the millisecond TimeRange.
	StartNs *string `json:"startNs,omitempty"`
	EndNs   *string `json:"endNs,omitempty"`
}

type ResponseOpts struct {
	logsDataplane bool
}

func parseQueryModel(raw json.RawMessage) (*QueryJSONModel, error) {
	model := &QueryJSONModel{}
	err := json.Unmarshal(raw, model)
	if err != nil {
		return nil, backend.DownstreamError(fmt.Errorf("failed to parse query model: %w", err))
	}
	return model, nil
}

func (ds *DataSource) CallResource(ctx context.Context, req *backend.CallResourceRequest, sender backend.CallResourceResponseSender) error {
	logger := ds.logger.FromContext(ctx)
	return callResource(ctx, req, sender, ds.info, logger, ds.tracer)
}

func callResource(ctx context.Context, req *backend.CallResourceRequest, sender backend.CallResourceResponseSender, dsInfo *datasourceInfo, plog log.Logger, tracer trace.Tracer) error {
	url := req.URL

	lokiURL := fmt.Sprintf("/loki/api/v1/%s", url)

	// Reject resource paths that escape the /loki/api/v1/ prefix. neturl.Parse
	// decodes percent-encoded segments so this catches both raw and encoded "../".
	parsed, perr := neturl.Parse(lokiURL)
	if perr != nil {
		return sender.Send(&backend.CallResourceResponse{Status: http.StatusBadRequest})
	}
	if cleaned := path.Clean(parsed.Path); cleaned != "/loki/api/v1" && !strings.HasPrefix(cleaned, "/loki/api/v1/") {
		return sender.Send(&backend.CallResourceResponse{Status: http.StatusBadRequest})
	}

	ctx, span := tracer.Start(ctx, "datasource.loki.CallResource", trace.WithAttributes(
		attribute.String("url", lokiURL),
	))
	defer span.End()

	api := newLokiAPI(dsInfo.HTTPClient, dsInfo.URL, plog, tracer)

	var rawLokiResponse RawLokiResponse
	var err error

	// suggestions is a resource endpoint that will return label and label value suggestions based
	// on queries and the existing scope. By moving this to the backend we can use the logql parser to
	// rewrite queries safely.
	if req.Method == http.MethodPost && strings.EqualFold(req.Path, "suggestions") {
		rawLokiResponse, err = GetSuggestions(ctx, api, req)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			plog.FromContext(ctx).Error("Failed to get suggestions from loki", "err", err)
			return err
		}
	} else if req.Method == http.MethodPost && strings.EqualFold(req.Path, "validateQuery") {
		// validateQuery returns the index stats of the data a query reads, over the
		// window the plugin reads, so callers don't have to resolve the window themselves.
		rawLokiResponse, err = ValidateQuery(ctx, api, req, dsInfo.MaxLines, isFeatureEnabled(ctx, flagLogQLScope))
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			plog.FromContext(ctx).Error("Failed to validate query with loki", "err", err)
			return err
		}
	} else {
		rawLokiResponse, err = api.RawQuery(ctx, lokiURL)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			plog.Error("Failed resource call from loki", "err", err, "url", lokiURL)
			return err
		}
	}

	respHeaders := map[string][]string{
		"content-type": {"application/json"},
	}

	// frontend sets the X-Grafana-Cache with the desired response cache control value
	if len(req.GetHTTPHeaders().Get("X-Grafana-Cache")) > 0 {
		respHeaders["X-Grafana-Cache"] = []string{"y"}
		respHeaders["Cache-Control"] = []string{req.GetHTTPHeaders().Get("X-Grafana-Cache")}
	}

	if rawLokiResponse.Encoding != "" {
		respHeaders["content-encoding"] = []string{rawLokiResponse.Encoding}
	}
	return sender.Send(&backend.CallResourceResponse{
		Status:  rawLokiResponse.Status,
		Headers: respHeaders,
		Body:    rawLokiResponse.Body,
	})
}

func (ds *DataSource) QueryData(ctx context.Context, req *backend.QueryDataRequest) (*backend.QueryDataResponse, error) {
	_, fromAlert := req.Headers[fromAlertHeaderName]
	logger := ds.logger.FromContext(ctx).With("fromAlert", fromAlert)

	responseOpts := ResponseOpts{
		logsDataplane: isFeatureEnabled(ctx, flagLokiLogsDataplane),
	}

	return queryData(ctx, req, ds.info, responseOpts, ds.tracer, logger, isFeatureEnabled(ctx, flagLokiRunQueriesInParallel), isFeatureEnabled(ctx, flagLogQLScope))
}

func queryData(ctx context.Context, req *backend.QueryDataRequest, dsInfo *datasourceInfo, responseOpts ResponseOpts, tracer trace.Tracer, plog log.Logger, runInParallel bool, logQLScopes bool) (*backend.QueryDataResponse, error) {
	result := backend.NewQueryDataResponse()

	if len(req.Queries) == 0 {
		return result, fmt.Errorf("query contains no queries")
	}

	api := newLokiAPI(dsInfo.HTTPClient, dsInfo.URL, plog, tracer)

	start := time.Now()
	queries, err := parseQuery(req, logQLScopes, dsInfo.MaxLines)
	if err != nil {
		plog.Debug("Failed to prepare request to Loki", "error", err, "duration", time.Since(start), "queriesLength", len(queries), "stage", stagePrepareRequest)
		return result, err
	}

	plog.Debug("Prepared request to Loki", "duration", time.Since(start), "queriesLength", len(queries), "stage", stagePrepareRequest, "runInParallel", runInParallel)

	ctx, span := tracer.Start(ctx, "datasource.loki.queryData.runQueries", trace.WithAttributes(
		attribute.Bool("runInParallel", runInParallel),
		attribute.Int("queriesLength", len(queries)),
	))
	if req.GetHTTPHeader("X-Query-Group-Id") != "" {
		span.SetAttributes(attribute.String("query_group_id", req.GetHTTPHeader("X-Query-Group-Id")))
	}
	defer span.End()
	start = time.Now()

	// We are testing running of queries in parallel behind feature flag
	if runInParallel {
		resultLock := sync.Mutex{}
		err = concurrency.ForEachJob(ctx, len(queries), 10, func(ctx context.Context, idx int) error {
			query := queries[idx]
			queryRes := executeQuery(ctx, query, req, runInParallel, api, responseOpts, tracer, plog)

			resultLock.Lock()
			defer resultLock.Unlock()
			result.Responses[query.RefID] = queryRes
			return nil // errors are saved per-query,always return nil
		})
	} else {
		for _, query := range queries {
			queryRes := executeQuery(ctx, query, req, runInParallel, api, responseOpts, tracer, plog)
			result.Responses[query.RefID] = queryRes
		}
	}
	plog.Debug("Executed queries", "duration", time.Since(start), "queriesLength", len(queries), "runInParallel", runInParallel)

	return result, err
}

func executeQuery(ctx context.Context, query *lokiQuery, req *backend.QueryDataRequest, runInParallel bool, api *LokiAPI, responseOpts ResponseOpts, tracer trace.Tracer, plog log.Logger) backend.DataResponse {
	ctx, span := tracer.Start(ctx, "datasource.loki.queryData.runQueries.runQuery", trace.WithAttributes(
		attribute.Bool("runInParallel", runInParallel),
		attribute.String("expr", query.Expr),
		attribute.Int64("start_unixnano", query.Start.UnixNano()),
		attribute.Int64("stop_unixnano", query.End.UnixNano()),
	))
	if req.GetHTTPHeader("X-Query-Group-Id") != "" {
		span.SetAttributes(attribute.String("query_group_id", req.GetHTTPHeader("X-Query-Group-Id")))
	}

	defer span.End()

	queryRes, err := runQuery(ctx, api, query, responseOpts, plog)
	if queryRes == nil {
		// we always want to return a backend.DataResponse object, even if we received just an error
		queryRes = &backend.DataResponse{}
	}

	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		errResp := backend.ErrorResponseWithErrorSource(err)
		queryRes = &errResp
	}

	return *queryRes
}

// we extracted this part of the functionality to make it easy to unit-test it
func runQuery(ctx context.Context, api *LokiAPI, query *lokiQuery, responseOpts ResponseOpts, plog log.Logger) (*backend.DataResponse, error) {
	if query.SupportingQueryType == SupportingQueryLogsVolume && query.QueryType == QueryTypeRange && isFeatureEnabled(ctx, flagLokiLogsVolumeBoundaryCoverage) {
		return runLogsVolumeQuery(ctx, api, query, responseOpts, plog)
	}
	return runSingleQuery(ctx, api, query, responseOpts, plog)
}

func runSingleQuery(ctx context.Context, api *LokiAPI, query *lokiQuery, responseOpts ResponseOpts, plog log.Logger) (*backend.DataResponse, error) {
	res, err := api.DataQuery(ctx, *query, responseOpts)
	if err != nil {
		plog.Debug("Error querying loki", "error", err)
		return res, err
	}

	kept := res.Frames[:0]
	var statsOnly *data.Frame
	hasData := false
	for _, frame := range res.Frames {
		if frame.Name == queryGroupFrameName {
			kept = append(kept, frame)
			continue
		}
		// Promlib creates field-less "Query statistics" / "Warnings" frames
		// when Loki returns stats or notices but no series. Drop them, except
		// for one carrying the stats (see below).
		if len(frame.Fields) < 2 {
			if statsOnly == nil && frame.Meta != nil {
				if stats := parseStats(frame.Meta.Custom); len(stats) > 0 {
					frame.Meta.Stats = stats
					frame.Meta.Custom = nil
					statsOnly = frame
				}
			}
			continue
		}

		err = adjustFrame(frame, query, false, responseOpts.logsDataplane)
		if err != nil {
			plog.Debug("Error adjusting frame", "error", err)
			return res, err
		}
		kept = append(kept, frame)
		hasData = true
	}
	// A query that matches nothing still scans logs, and backend callers read
	// what it scanned from the stats. The frontend drops this frame before
	// query splitting sees it.
	if !hasData && statsOnly != nil {
		kept = append(kept, statsOnly)
	}
	res.Frames = kept

	return res, nil
}

func isFeatureEnabled(ctx context.Context, feature string) bool {
	return config.GrafanaConfigFromContext(ctx).FeatureToggles().IsEnabled(feature)
}
