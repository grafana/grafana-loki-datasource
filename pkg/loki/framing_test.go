package loki

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/data"
	"github.com/grafana/grafana-plugin-sdk-go/experimental"

	"github.com/stretchr/testify/require"
)

// NOTE: in these tests there several different json-content-types.
// different versions of Loki use different json-content-types.
// this is probably not important when we will parse them,
// but i wanted to test for all of them, to be sure.

func TestSuccessResponse(t *testing.T) {
	matrixQuery := lokiQuery{Expr: "up(ALERTS)", Step: time.Second * 42, QueryType: QueryTypeRange, Direction: DirectionBackward, RefID: "mq"}
	vectorQuery := lokiQuery{Expr: "query1", QueryType: QueryTypeInstant, Direction: DirectionBackward, RefID: "vq"}
	streamsQuery := lokiQuery{Expr: "query1", QueryType: QueryTypeRange, Direction: DirectionBackward, RefID: "sq"}

	tt := []struct {
		name     string
		filepath string
		query    lokiQuery
	}{
		{name: "parse a simple matrix response", filepath: "matrix_simple", query: matrixQuery},
		{name: "parse a matrix response with a time-gap in the middle", filepath: "matrix_gap", query: matrixQuery},
		// you can produce NaN by having a metric query and add ` / 0` to the end
		{name: "parse a matrix response with NaN", filepath: "matrix_nan", query: matrixQuery},
		// you can produce Infinity by using `quantile_over_time(42,` (value larger than 1)
		{name: "parse a matrix response with Infinity", filepath: "matrix_inf", query: matrixQuery},
		{name: "parse a matrix response with very small step value", filepath: "matrix_small_step", query: matrixQuery},

		// Prometheus handles the `__name__` label in a special way, but Loki should not.
		{name: "parse a matrix response with __name__ label normally", filepath: "matrix_name", query: matrixQuery},

		// loki adds stats to matrix-responses too
		{name: "parse a matrix response with stats", filepath: "matrix_with_stats", query: matrixQuery},

		{name: "parse a simple vector response", filepath: "vector_simple", query: vectorQuery},
		{name: "parse a vector response with special values", filepath: "vector_special_values", query: vectorQuery},

		{name: "parse a simple streams response", filepath: "streams_simple", query: streamsQuery},

		{name: "parse a streams response with parse errors", filepath: "streams_parse_errors", query: streamsQuery},

		{name: "parse an empty response", filepath: "empty", query: matrixQuery},

		{name: "parse structured metadata", filepath: "streams_structured_metadata", query: streamsQuery},
		{name: "parse structured metadata different labels each log line", filepath: "streams_structured_metadata_2", query: streamsQuery},

		{name: "parse warnings", filepath: "warning", query: streamsQuery},
	}

	runTest := func(folder string, path string, query lokiQuery, responseOpts ResponseOpts) {
		responseFileName := filepath.Join(folder, path+".json")
		goldenFileName := path + ".golden"

		//nolint:gosec
		bytes, err := os.ReadFile(responseFileName)
		require.NoError(t, err)

		dr, err := runQuery(context.Background(), makeMockedAPI(http.StatusOK, "application/json", bytes, nil), &query, responseOpts, backend.NewLoggerWith("logger", "test"))
		require.NoError(t, err)

		experimental.CheckGoldenJSONResponse(t, folder, goldenFileName, dr, false)
	}

	for _, test := range tt {
		t.Run(test.name, func(t *testing.T) {
			runTest("test_non_dataplane", test.filepath, test.query, ResponseOpts{logsDataplane: false})
			runTest("testdata_dataplane", test.filepath, test.query, ResponseOpts{logsDataplane: true})
		})
	}
}

func TestEmptyMetricResponseKeepsStatsOnFieldlessFrame(t *testing.T) {
	body := []byte(`{
		"status": "success",
		"data": {
			"resultType": "vector",
			"result": [],
			"stats": {
				"summary": {
					"execTime": 0.001,
					"totalBytesProcessed": 12345,
					"totalLinesProcessed": 0
				}
			}
		}
	}`)
	query := lokiQuery{Expr: "count_over_time({app=\"foo\"}[1m])", QueryType: QueryTypeInstant, Direction: DirectionBackward, RefID: "A"}

	dr, err := runQuery(context.Background(), makeMockedAPI(http.StatusOK, "application/json", body, nil), &query, ResponseOpts{}, backend.NewLoggerWith("logger", "test"))
	require.NoError(t, err)
	require.Len(t, dr.Frames, 1)
	require.Less(t, len(dr.Frames[0].Fields), 2)
	require.Contains(t, dr.Frames[0].Meta.Stats, data.QueryStat{FieldConfig: data.FieldConfig{DisplayName: statSummaryTotalBytesProcessed, Unit: "decbytes"}, Value: 12345})
}

func TestEmptyMetricResponseOmitsMissingByteCount(t *testing.T) {
	run := func(summary string) *data.Frame {
		body := []byte(`{"status": "success", "data": {"resultType": "vector", "result": [], "stats": {"summary": ` + summary + `}}}`)
		query := lokiQuery{Expr: "count_over_time({app=\"foo\"}[1m])", QueryType: QueryTypeInstant, Direction: DirectionBackward, RefID: "A"}
		dr, err := runQuery(context.Background(), makeMockedAPI(http.StatusOK, "application/json", body, nil), &query, ResponseOpts{}, backend.NewLoggerWith("logger", "test"))
		require.NoError(t, err)
		require.Len(t, dr.Frames, 1)
		require.Nil(t, dr.Frames[0].Meta.Custom)
		return dr.Frames[0]
	}
	statNames := func(f *data.Frame) []string {
		names := []string{}
		for _, s := range f.Meta.Stats {
			names = append(names, s.DisplayName)
		}
		return names
	}

	omitted := run(`{"execTime": 0.001}`)
	require.Contains(t, statNames(omitted), statSummaryExecTime)
	require.NotContains(t, statNames(omitted), statSummaryTotalBytesProcessed)

	zero := run(`{"execTime": 0.001, "totalBytesProcessed": 0}`)
	require.Contains(t, zero.Meta.Stats, data.QueryStat{FieldConfig: data.FieldConfig{DisplayName: statSummaryTotalBytesProcessed, Unit: "decbytes"}, Value: 0})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestEmptyMetricResponseKeepsQueryGroupFrame(t *testing.T) {
	body := []byte(`{"status": "success", "data": {"resultType": "matrix", "result": []}}`)
	api := makeMockedAPI(http.StatusOK, "application/json", body, nil)
	transport := api.client.Transport
	api.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(req)
		resp.Header.Set("X-Loki-Query-Group-Estimated-Bytes", "1000")
		return resp, err
	})
	query := lokiQuery{Expr: "count_over_time({app=\"foo\"}[1m])", Step: time.Second, QueryType: QueryTypeRange, Direction: DirectionBackward, RefID: "A"}

	dr, err := runQuery(context.Background(), api, &query, ResponseOpts{}, backend.NewLoggerWith("logger", "test"))
	require.NoError(t, err)
	require.Equal(t, data.Frames{newQueryGroupFrame("A", "1000")}, dr.Frames)
}

func TestEmptyMetricResponseKeepsStatsNextToQueryGroupFrame(t *testing.T) {
	body := []byte(`{"status": "success", "data": {"resultType": "matrix", "result": [], "stats": {"summary": {"totalBytesProcessed": 12345}}}}`)
	api := makeMockedAPI(http.StatusOK, "application/json", body, nil)
	transport := api.client.Transport
	api.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(req)
		resp.Header.Set("X-Loki-Query-Group-Estimated-Bytes", "1000")
		return resp, err
	})
	query := lokiQuery{Expr: "count_over_time({app=\"foo\"}[1m])", Step: time.Second, QueryType: QueryTypeRange, Direction: DirectionBackward, RefID: "A"}

	dr, err := runQuery(context.Background(), api, &query, ResponseOpts{}, backend.NewLoggerWith("logger", "test"))
	require.NoError(t, err)
	require.Len(t, dr.Frames, 2)
	require.Equal(t, newQueryGroupFrame("A", "1000"), dr.Frames[0])
	require.Contains(t, dr.Frames[1].Meta.Stats, data.QueryStat{FieldConfig: data.FieldConfig{DisplayName: statSummaryTotalBytesProcessed, Unit: "decbytes"}, Value: 12345})
}

func TestEmptyLogsResponseWithStatsKeepsLogsFrame(t *testing.T) {
	body := []byte(`{
		"status": "success",
		"data": {
			"resultType": "streams",
			"result": [],
			"stats": {
				"summary": {
					"execTime": 0.001,
					"totalBytesProcessed": 0,
					"totalLinesProcessed": 0
				}
			}
		}
	}`)
	query := lokiQuery{Expr: `{app="foo"}`, QueryType: QueryTypeRange, Direction: DirectionBackward, RefID: "A"}

	dr, err := runQuery(context.Background(), makeMockedAPI(http.StatusOK, "application/json", body, nil), &query, ResponseOpts{}, backend.NewLoggerWith("logger", "test"))
	require.NoError(t, err)
	require.Len(t, dr.Frames, 1)
	require.GreaterOrEqual(t, len(dr.Frames[0].Fields), 4)
	require.NotEqual(t, "Query statistics", dr.Frames[0].Name)
}

func TestEmptyMetricResponseWithOnlyWarningsDropsPlaceholderFrame(t *testing.T) {
	body := []byte(`{
		"status": "success",
		"warnings": ["Some logs may have been dropped by Adaptive Logs sampling"],
		"data": {
			"resultType": "matrix",
			"result": []
		}
	}`)
	query := lokiQuery{Expr: "count_over_time({app=\"foo\"}[1m])", Step: time.Second, QueryType: QueryTypeRange, Direction: DirectionBackward, RefID: "A"}

	dr, err := runQuery(context.Background(), makeMockedAPI(http.StatusOK, "application/json", body, nil), &query, ResponseOpts{}, backend.NewLoggerWith("logger", "test"))
	require.NoError(t, err)
	require.Empty(t, dr.Frames)
}

func TestErrorResponse(t *testing.T) {
	// NOTE: when there is an error-response, it comes with
	// HTTP code 400, and the format seems to change between versions:
	// 2.3.x: content-type=text/plain, content is plaintext
	// 2.4.x+: content-type=application/json, content is plaintext: https://github.com/grafana/loki/issues/4844
	// we should always be able to to return some kind of error message
	tt := []struct {
		name         string
		body         []byte
		contentType  string
		errorMessage string
	}{
		{
			name: "parse an error response in JSON",
			body: []byte(`
			{
				"status": "error",
				"code": 400,
				"message": "parse error at line 1, col 8: something is wrong"
			}`),
			contentType:  "application/json; charset=utf-8",
			errorMessage: "parse error at line 1, col 8: something is wrong",
		},
		{
			name:         "parse a non-json error body with json content type",
			body:         []byte("parse error at line 1, col 8: something is wrong"),
			contentType:  "application/json; charset=UTF-8",
			errorMessage: "parse error at line 1, col 8: something is wrong",
		},
		{
			name:         "parse an error response in plain text",
			body:         []byte("parse error at line 1, col 8: something is wrong"),
			contentType:  "text/plain; charset=utf-8",
			errorMessage: "parse error at line 1, col 8: something is wrong",
		},
		{
			name:         "parse an error response that is broken JSON",
			body:         []byte(`{"message":"error message but the JSON is not finished`),
			contentType:  "text/plain; charset=utf-8",
			errorMessage: `{"message":"error message but the JSON is not finished`,
		},
	}

	for _, test := range tt {
		t.Run(test.name, func(t *testing.T) {
			dr, err := runQuery(context.Background(), makeMockedAPI(400, test.contentType, test.body, nil), &lokiQuery{QueryType: QueryTypeRange, Direction: DirectionBackward}, ResponseOpts{}, backend.NewLoggerWith("logger", "test"))
			require.NoError(t, err)
			require.Len(t, dr.Frames, 0)
			require.Equal(t, dr.Error.Error(), test.errorMessage)
			require.Equal(t, dr.ErrorSource, backend.ErrorSourceDownstream)
		})
	}
}

func TestErrorsFromResponseCodes(t *testing.T) {
	tt := []struct {
		name        string
		statusCode  int
		errorSource backend.ErrorSource
	}{
		{
			name:        "parse response with status code 400 into correct error",
			statusCode:  400,
			errorSource: backend.ErrorSourceDownstream,
		},
		{
			name:        "parse response with status code 406 into correct error",
			statusCode:  406,
			errorSource: backend.ErrorSourcePlugin,
		},
		{
			name:        "parse response with status code 413 into correct error",
			statusCode:  413,
			errorSource: backend.ErrorSourcePlugin,
		},
		{
			name:        "parse response with status code 500 into correct error",
			statusCode:  500,
			errorSource: backend.ErrorSourceDownstream,
		},
		{
			name:        "parse response with status code 501 into correct error",
			statusCode:  501,
			errorSource: backend.ErrorSourcePlugin,
		},
	}

	errorString := "parse error at line 1, col 8: something is wrong"
	contentType := "application/json; charset=UTF-8"

	for _, test := range tt {
		t.Run(test.name, func(t *testing.T) {
			dr, _ := runQuery(context.Background(), makeMockedAPI(test.statusCode, contentType, []byte(errorString), nil), &lokiQuery{QueryType: QueryTypeRange, Direction: DirectionBackward}, ResponseOpts{}, backend.NewLoggerWith("logger", "test"))
			require.Len(t, dr.Frames, 0)
			require.Equal(t, dr.Error.Error(), errorString)
			require.Equal(t, dr.ErrorSource, test.errorSource)
		})
	}
}
