package loki

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/grafana/dskit/concurrency"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/prometheus/prometheus/model/labels"
)

const validateQueryConcurrency = 4

// ValidateQueryRequest is the request body for the validateQuery resource. Query
// is the query as the query editor sends it, with intervalMs, so the window is
// resolved by the same code that runs it.
type ValidateQueryRequest struct {
	Query json.RawMessage   `json:"query"`
	Range backend.TimeRange `json:"range"`
}

type validateQueryHeader struct {
	RefID      string `json:"refId"`
	IntervalMs int64  `json:"intervalMs"`
}

// QueryStats is what Loki's index reports for the data a query reads.
type QueryStats struct {
	Bytes   int64 `json:"bytes"`
	Chunks  int64 `json:"chunks"`
	Streams int64 `json:"streams"`
	Entries int64 `json:"entries"`
}

// ValidateQueryResponse reports whether the query is valid and how much data it
// reads. A query that can't be read is IsError with a message, and the call
// still succeeds. A call that can't reach Loki fails.
type ValidateQueryResponse struct {
	IsValid    bool        `json:"isValid"`
	IsError    bool        `json:"isError"`
	Error      string      `json:"error"`
	Statistics *QueryStats `json:"statistics"`
	// WindowStart and WindowEnd are the span Loki reads for the query: the earliest start and the
	// latest end of its selectors' windows, after startNs and endNs, each range vector and each
	// offset are applied. They are not set when the query can't be read.
	WindowStart *time.Time `json:"windowStart,omitempty"`
	WindowEnd   *time.Time `json:"windowEnd,omitempty"`
	// Query is the query as it is sent to Loki, with variables and scopes applied.
	Query string `json:"query"`
}

// indexStatsResponse is Loki's index/stats response. The fields are pointers so
// that a response without them is an error and not an estimate of zero.
type indexStatsResponse struct {
	Bytes   *int64 `json:"bytes"`
	Chunks  *int64 `json:"chunks"`
	Streams *int64 `json:"streams"`
	Entries *int64 `json:"entries"`
}

// statsWindow is a selector and the time window Loki reads it over.
type statsWindow struct {
	selector string
	start    time.Time
	end      time.Time
}

func (w statsWindow) key() string {
	return fmt.Sprintf("%s|%d|%d", w.selector, w.start.UnixNano(), w.end.UnixNano())
}

// ValidateQuery returns the index stats for the data a query reads. The query is
// judged on the window Loki reads and not on the request range: each range
// vector is widened by its interval and moved back by its offset, and the
// scopes, startNs and endNs, and $__auto and $__interval are resolved as they
// are when the query runs.
func ValidateQuery(ctx context.Context, lokiAPI *LokiAPI, req *backend.CallResourceRequest, fallbackMaxLines int, logqlScopesEnabled bool) (RawLokiResponse, error) {
	var body ValidateQueryRequest
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return validateBadRequest(fmt.Errorf("invalid validateQuery request: %w", err)), nil
	}
	if len(body.Query) == 0 || string(body.Query) == "null" {
		return validateBadRequest(fmt.Errorf("validateQuery request contains no query")), nil
	}

	var header validateQueryHeader
	if err := json.Unmarshal(body.Query, &header); err != nil {
		return validateBadRequest(fmt.Errorf("invalid query: %w", err)), nil
	}

	queries, err := parseQuery(&backend.QueryDataRequest{Queries: []backend.DataQuery{{
		RefID:     header.RefID,
		Interval:  time.Duration(header.IntervalMs) * time.Millisecond,
		TimeRange: body.Range,
		JSON:      body.Query,
	}}}, logqlScopesEnabled, fallbackMaxLines)
	if err != nil {
		return validateResponse(ValidateQueryResponse{IsError: true, Error: err.Error()})
	}
	query := queries[0]

	windows, err := queryStatsWindows(query)
	if err != nil {
		return validateResponse(ValidateQueryResponse{IsError: true, Error: err.Error(), Query: query.Expr})
	}

	distinct := map[string]statsWindow{}
	for _, w := range windows {
		distinct[w.key()] = w
	}
	stats, err := fetchIndexStats(ctx, lokiAPI, distinct)
	if err != nil {
		return RawLokiResponse{}, err
	}

	// A window that a query reads twice is counted once, as the same data.
	var total QueryStats
	for key := range distinct {
		s := stats[key]
		total.Bytes = saturatingAdd(total.Bytes, s.Bytes)
		total.Chunks = saturatingAdd(total.Chunks, s.Chunks)
		total.Streams = saturatingAdd(total.Streams, s.Streams)
		total.Entries = saturatingAdd(total.Entries, s.Entries)
	}
	windowStart, windowEnd := windowSpan(windows)
	return validateResponse(ValidateQueryResponse{IsValid: true, Statistics: &total, WindowStart: &windowStart, WindowEnd: &windowEnd, Query: query.Expr})
}

// windowSpan is the earliest start and the latest end of the windows, so a caller that checks how far
// back or how long a query reads judges the widest span Loki reads.
func windowSpan(windows []statsWindow) (start, end time.Time) {
	start, end = windows[0].start, windows[0].end
	for _, w := range windows[1:] {
		if w.start.Before(start) {
			start = w.start
		}
		if w.end.After(end) {
			end = w.end
		}
	}
	return start, end
}

// queryStatsWindows returns the selectors a query reads and the window of each.
func queryStatsWindows(query *lokiQuery) ([]statsWindow, error) {
	expr, err := syntax.ParseExprWithoutValidation(query.Expr)
	if err != nil {
		return nil, backend.DownstreamError(fmt.Errorf("failed to parse query: %w", err))
	}

	if selector, ok := expr.(syntax.LogSelectorExpr); ok {
		window, err := newStatsWindow(selector.Matchers(), query.Start, query.End)
		if err != nil {
			return nil, err
		}
		return []statsWindow{window}, nil
	}

	var windows []statsWindow
	var walkErr error
	expr.Walk(func(e syntax.Expr) bool {
		logRange, ok := e.(*syntax.LogRangeExpr)
		if !ok {
			return true
		}

		// A range vector read at time t covers (t - offset - interval, t - offset].
		// An instant query is read at its end only, and a range query at every
		// step from its start to its end.
		lookback := saturatingAddDuration(logRange.Interval, logRange.Offset)
		start, end := query.Start, query.End
		if query.QueryType == QueryTypeInstant {
			start = query.End
		}
		window, err := newStatsWindow(logRange.Left.Matchers(), shiftBack(start, lookback), shiftBack(end, logRange.Offset))
		if err != nil {
			walkErr = err
			return false
		}
		windows = append(windows, window)
		return false
	})
	if walkErr != nil {
		return nil, walkErr
	}
	if len(windows) == 0 {
		return nil, backend.DownstreamError(fmt.Errorf("query reads no log selector"))
	}
	return windows, nil
}

func newStatsWindow(matchers []*labels.Matcher, start, end time.Time) (statsWindow, error) {
	if len(matchers) == 0 {
		return statsWindow{}, backend.DownstreamError(fmt.Errorf("query has no stream selector"))
	}
	// Loki cannot read before the Unix epoch, and a window that ends before it starts is empty.
	if start.Before(time.Unix(0, 0)) {
		start = time.Unix(0, 0)
	}
	if end.Before(start) {
		end = start
	}
	return statsWindow{selector: (&syntax.MatchersExpr{Mts: matchers}).String(), start: start, end: end}, nil
}

// shiftBack moves t back by d. A negative d, as in "offset -1h", moves it forward.
func shiftBack(t time.Time, d time.Duration) time.Time {
	if d == math.MinInt64 {
		d = math.MaxInt64
	}
	return t.Add(-d)
}

func saturatingAddDuration(a, b time.Duration) time.Duration {
	return time.Duration(saturatingAdd(int64(a), int64(b)))
}

func saturatingAdd(a, b int64) int64 {
	sum := a + b
	if a > 0 && b > 0 && sum < 0 {
		return math.MaxInt64
	}
	if a < 0 && b < 0 && sum >= 0 {
		return math.MinInt64
	}
	return sum
}

func fetchIndexStats(ctx context.Context, lokiAPI *LokiAPI, windows map[string]statsWindow) (map[string]QueryStats, error) {
	keys := make([]string, 0, len(windows))
	for key := range windows {
		keys = append(keys, key)
	}

	var mu sync.Mutex
	stats := make(map[string]QueryStats, len(keys))
	err := concurrency.ForEachJob(ctx, len(keys), validateQueryConcurrency, func(ctx context.Context, i int) error {
		s, err := indexStats(ctx, lokiAPI, windows[keys[i]])
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		stats[keys[i]] = s
		return nil
	})
	if err != nil {
		return nil, err
	}
	return stats, nil
}

func indexStats(ctx context.Context, lokiAPI *LokiAPI, w statsWindow) (QueryStats, error) {
	values := url.Values{}
	values.Set("query", w.selector)
	values.Set("start", strconv.FormatInt(w.start.UnixNano(), 10))
	values.Set("end", strconv.FormatInt(w.end.UnixNano(), 10))

	resp, err := lokiAPI.RawQuery(ctx, "/loki/api/v1/index/stats?"+values.Encode())
	if err != nil {
		return QueryStats{}, err
	}
	if resp.Status/100 != 2 {
		return QueryStats{}, backend.DownstreamError(fmt.Errorf("loki index stats returned status %d: %s", resp.Status, resp.Body))
	}

	var decoded indexStatsResponse
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return QueryStats{}, fmt.Errorf("failed to decode loki index stats: %w", err)
	}
	if decoded.Bytes == nil || decoded.Chunks == nil || decoded.Streams == nil || decoded.Entries == nil {
		return QueryStats{}, backend.DownstreamError(fmt.Errorf("loki index stats response is missing fields"))
	}
	return QueryStats{Bytes: *decoded.Bytes, Chunks: *decoded.Chunks, Streams: *decoded.Streams, Entries: *decoded.Entries}, nil
}

func validateResponse(resp ValidateQueryResponse) (RawLokiResponse, error) {
	body, err := json.Marshal(resp)
	if err != nil {
		return RawLokiResponse{}, err
	}
	return RawLokiResponse{Body: body, Status: http.StatusOK}, nil
}

func validateBadRequest(err error) RawLokiResponse {
	body, _ := json.Marshal(lokiResponseError{Message: err.Error()})
	return RawLokiResponse{Body: body, Status: http.StatusBadRequest}
}
