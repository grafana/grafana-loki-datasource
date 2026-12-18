package loki

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/tracing"
	"github.com/stretchr/testify/require"
)

type statsCall struct {
	selector string
	start    time.Time
	end      time.Time
}

type statsRoundTripper struct {
	mu     sync.Mutex
	calls  []statsCall
	status int
	// body is the response for a selector, and the default for the others.
	body map[string]string
}

func (rt *statsRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	q := req.URL.Query()
	start, _ := strconv.ParseInt(q.Get("start"), 10, 64)
	end, _ := strconv.ParseInt(q.Get("end"), 10, 64)
	selector := q.Get("query")

	rt.mu.Lock()
	rt.calls = append(rt.calls, statsCall{selector: selector, start: time.Unix(0, start).UTC(), end: time.Unix(0, end).UTC()})
	rt.mu.Unlock()

	body, ok := rt.body[selector]
	if !ok {
		body = `{"streams":1,"chunks":2,"bytes":100,"entries":4}`
	}
	status := rt.status
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

var (
	statsFrom = time.UnixMilli(1_700_000_000_000).UTC()
	statsTo   = statsFrom.Add(time.Hour)
)

func runValidateQuery(t *testing.T, rt *statsRoundTripper, query string) (ValidateQueryResponse, RawLokiResponse, error) {
	t.Helper()
	api := newLokiAPI(&http.Client{Transport: rt}, "http://localhost:9999", backend.NewLoggerWith("logger", "test"), tracing.DefaultTracer())

	body, err := json.Marshal(ValidateQueryRequest{
		Query: json.RawMessage(query),
		Range: backend.TimeRange{From: statsFrom, To: statsTo},
	})
	require.NoError(t, err)

	raw, err := ValidateQuery(context.Background(), api, &backend.CallResourceRequest{Body: body}, 1000, false)
	var resp ValidateQueryResponse
	if err == nil && raw.Status == http.StatusOK {
		require.NoError(t, json.Unmarshal(raw.Body, &resp))
	}
	return resp, raw, err
}

func statsQuery(refID, expr, queryType string, extra string) string {
	return fmt.Sprintf(`{"refId":%q,"expr":%q,"queryType":%q,"intervalMs":1000%s}`, refID, expr, queryType, extra)
}

func TestValidateQueryWindows(t *testing.T) {
	const (
		day    = 24 * time.Hour
		stream = `{job="a"}`
	)

	tests := []struct {
		name      string
		query     string
		wantStart time.Time
		wantEnd   time.Time
	}{
		{
			name:      "log query is read over the request range",
			query:     statsQuery("A", `{job="a"}`, "range", ""),
			wantStart: statsFrom,
			wantEnd:   statsTo,
		},
		{
			name:      "range vector widens the start by its interval",
			query:     statsQuery("A", `count_over_time({job="a"}[30d])`, "range", ""),
			wantStart: statsFrom.Add(-30 * day),
			wantEnd:   statsTo,
		},
		{
			name:      "offset moves both ends back",
			query:     statsQuery("A", `count_over_time({job="a"}[1m] offset 14d)`, "range", ""),
			wantStart: statsFrom.Add(-14*day - time.Minute),
			wantEnd:   statsTo.Add(-14 * day),
		},
		{
			name:      "a negative offset moves the end forward",
			query:     statsQuery("A", `count_over_time({job="a"}[1m] offset -1h)`, "range", ""),
			wantStart: statsFrom.Add(-time.Minute + time.Hour),
			wantEnd:   statsTo.Add(time.Hour),
		},
		{
			name:      "an instant query reads one interval back from its end",
			query:     statsQuery("A", `count_over_time({job="a"}[5m])`, "instant", ""),
			wantStart: statsTo.Add(-5 * time.Minute),
			wantEnd:   statsTo,
		},
		{
			name:      "an instant query resolves $__auto to the whole range",
			query:     statsQuery("A", `count_over_time({job="a"}[$__auto])`, "instant", ""),
			wantStart: statsTo.Add(-time.Hour),
			wantEnd:   statsTo,
		},
		{
			name:      "a range query resolves $__auto to the step",
			query:     statsQuery("A", `count_over_time({job="a"}[$__auto])`, "range", `,"step":"1m"`),
			wantStart: statsFrom.Add(-time.Minute),
			wantEnd:   statsTo,
		},
		{
			name:      "startNs and endNs replace the request range",
			query:     statsQuery("A", `{job="a"}`, "range", fmt.Sprintf(`,"startNs":"%d","endNs":"%d"`, statsFrom.Add(10*time.Minute).UnixNano(), statsFrom.Add(20*time.Minute).UnixNano())),
			wantStart: statsFrom.Add(10 * time.Minute),
			wantEnd:   statsFrom.Add(20 * time.Minute),
		},
		{
			name:      "a window before the Unix epoch is clamped to it",
			query:     statsQuery("A", `count_over_time({job="a"}[1m] offset 200y)`, "range", ""),
			wantStart: time.Unix(0, 0).UTC(),
			wantEnd:   time.Unix(0, 0).UTC(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt := &statsRoundTripper{}
			resp, _, err := runValidateQuery(t, rt, tt.query)
			require.NoError(t, err)
			require.True(t, resp.IsValid)
			require.NotNil(t, resp.WindowStart)
			require.NotNil(t, resp.WindowEnd)
			require.Equal(t, tt.wantStart, resp.WindowStart.UTC(), "the window is the one that was measured")
			require.Equal(t, tt.wantEnd, resp.WindowEnd.UTC())

			require.Len(t, rt.calls, 1)
			require.Equal(t, stream, rt.calls[0].selector)
			require.Equal(t, tt.wantStart, rt.calls[0].start)
			require.Equal(t, tt.wantEnd, rt.calls[0].end)
			require.Equal(t, &QueryStats{Bytes: 100, Chunks: 2, Streams: 1, Entries: 4}, resp.Statistics)
		})
	}
}

func TestValidateQuerySelectors(t *testing.T) {
	t.Run("each selector in a binary expression is measured over its own window and summed", func(t *testing.T) {
		rt := &statsRoundTripper{body: map[string]string{
			`{a="1"}`: `{"streams":1,"chunks":1,"bytes":10,"entries":1}`,
			`{b="2"}`: `{"streams":2,"chunks":3,"bytes":20,"entries":5}`,
		}}
		resp, _, err := runValidateQuery(t, rt, statsQuery("A", `count_over_time({a="1"}[5m]) / count_over_time({b="2"}[1h])`, "range", ""))
		require.NoError(t, err)

		starts := map[string]time.Time{}
		for _, c := range rt.calls {
			starts[c.selector] = c.start
		}
		require.Equal(t, map[string]time.Time{
			`{a="1"}`: statsFrom.Add(-5 * time.Minute),
			`{b="2"}`: statsFrom.Add(-time.Hour),
		}, starts)
		require.Equal(t, &QueryStats{Bytes: 30, Chunks: 4, Streams: 3, Entries: 6}, resp.Statistics)
		require.Equal(t, statsFrom.Add(-time.Hour), resp.WindowStart.UTC(), "the window starts at the earliest selector start")
		require.Equal(t, statsTo, resp.WindowEnd.UTC(), "and ends at the latest selector end")
	})

	t.Run("the window spans selectors that read different times", func(t *testing.T) {
		resp, _, err := runValidateQuery(t, &statsRoundTripper{}, statsQuery("A", `count_over_time({a="1"}[5m] offset 7d) / count_over_time({b="2"}[1m])`, "range", ""))
		require.NoError(t, err)

		require.Equal(t, statsFrom.Add(-7*24*time.Hour-5*time.Minute), resp.WindowStart.UTC())
		require.Equal(t, statsTo, resp.WindowEnd.UTC(), "the later end is the selector with no offset")
	})

	t.Run("a window that is read twice is asked for and counted once", func(t *testing.T) {
		rt := &statsRoundTripper{}
		resp, _, err := runValidateQuery(t, rt, statsQuery("A", `count_over_time({job="a"}[5m]) + count_over_time({job="a"}[5m])`, "range", ""))
		require.NoError(t, err)

		require.Len(t, rt.calls, 1)
		require.Equal(t, int64(100), resp.Statistics.Bytes)
	})

	t.Run("the response carries the query as it is sent to Loki", func(t *testing.T) {
		resp, _, err := runValidateQuery(t, &statsRoundTripper{}, statsQuery("A", `count_over_time({job="a"}[$__auto])`, "instant", ""))
		require.NoError(t, err)
		require.Equal(t, `count_over_time({job="a"}[3600s])`, resp.Query)
	})
}

func TestValidateQueryErrors(t *testing.T) {
	for name, body := range map[string]string{
		"a request without a query":        `{"range":{"from":"2023-11-14T22:13:20Z","to":"2023-11-14T23:13:20Z"}}`,
		"a request with a null query":      `{"query":null,"range":{"from":"2023-11-14T22:13:20Z","to":"2023-11-14T23:13:20Z"}}`,
		"a request that is not valid JSON": `{`,
	} {
		t.Run(name+" is rejected", func(t *testing.T) {
			rt := &statsRoundTripper{}
			api := newLokiAPI(&http.Client{Transport: rt}, "http://localhost:9999", backend.NewLoggerWith("logger", "test"), tracing.DefaultTracer())

			raw, err := ValidateQuery(context.Background(), api, &backend.CallResourceRequest{Body: []byte(body)}, 1000, false)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, raw.Status)
			require.Empty(t, rt.calls)
		})
	}

	t.Run("an invalid query is reported in the response, without asking Loki", func(t *testing.T) {
		rt := &statsRoundTripper{}
		resp, raw, err := runValidateQuery(t, rt, statsQuery("A", `count_over_time({job="a"}[`, "range", ""))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, raw.Status)
		require.False(t, resp.IsValid)
		require.True(t, resp.IsError)
		require.NotEmpty(t, resp.Error)
		require.Nil(t, resp.Statistics)
		require.Nil(t, resp.WindowStart)
		require.Nil(t, resp.WindowEnd)
		require.Empty(t, rt.calls)
	})

	t.Run("a query that reads nothing is valid, with no statistics and no call to Loki", func(t *testing.T) {
		for name, expr := range map[string]string{"scalar": `vector(1)`, "empty": ``, "blank": "  \n"} {
			rt := &statsRoundTripper{}
			resp, raw, err := runValidateQuery(t, rt, statsQuery("A", expr, "range", ""))
			require.NoError(t, err, name)
			require.Equal(t, http.StatusOK, raw.Status, name)
			require.True(t, resp.IsValid, name+": "+resp.Error)
			require.False(t, resp.IsError, name)
			require.Nil(t, resp.Statistics, name)
			require.Nil(t, resp.WindowStart, name)
			require.Empty(t, rt.calls, name)
		}
	})

	t.Run("an invalid query type is reported in the response", func(t *testing.T) {
		resp, raw, err := runValidateQuery(t, &statsRoundTripper{}, statsQuery("A", `{job="a"}`, "bogus", ""))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, raw.Status)
		require.True(t, resp.IsError)
	})

	t.Run("a stats response without bytes is an error, not an estimate of zero", func(t *testing.T) {
		rt := &statsRoundTripper{body: map[string]string{`{job="a"}`: `{"streams":1,"chunks":2,"entries":4}`}}
		_, _, err := runValidateQuery(t, rt, statsQuery("A", `{job="a"}`, "range", ""))
		require.Error(t, err)
	})

	t.Run("a Loki error is an error", func(t *testing.T) {
		rt := &statsRoundTripper{status: http.StatusBadRequest, body: map[string]string{`{job="a"}`: `{"message":"bad"}`}}
		_, _, err := runValidateQuery(t, rt, statsQuery("A", `{job="a"}`, "range", ""))
		require.Error(t, err)
	})
}

func TestSaturatingAdd(t *testing.T) {
	require.Equal(t, int64(3), saturatingAdd(1, 2))
	require.Equal(t, int64(1<<63-1), saturatingAdd(1<<63-1, 1))
	require.Equal(t, int64(-1<<63), saturatingAdd(-1<<63, -1))
}
