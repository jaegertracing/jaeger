// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogojsonpb "github.com/gogo/protobuf/jsonpb"
	gogoproto "github.com/gogo/protobuf/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/apiv3/mocks"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	_ "github.com/jaegertracing/jaeger/internal/gogocodec" // force gogo codec registration
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

// Utility functions used from http_gateway_test.go.

const (
	snapshotLocation = "./snapshots/"
)

// Snapshots can be regenerated via:
//
//	REGENERATE_SNAPSHOTS=true go test -v ./cmd/jaeger/internal/extension/jaegerquery/internal/apiv3/...
var (
	regenerateSnapshots = os.Getenv("REGENERATE_SNAPSHOTS") == "true"
	traceID             = pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1})
)

// errMissingTraceTimeRange is the refusal of the query service for a trace search without a time range.
var errMissingTraceTimeRange = fmt.Errorf("%w: min and max start time are required", tracestore.ErrInvalidQuery)

// errMissingSpanTimeRange is the refusal of the query service for a span search without a time range.
var errMissingSpanTimeRange = fmt.Errorf("%w: start_time_min and start_time_max are required", tracestore.ErrInvalidQuery)

// newQueryServiceMock returns a mock of the query service that fails the test when an expected call was not made. The
// mock is not bound to t, because a handler runs on a goroutine of the server, where failing the test for an unexpected
// call would leave the client waiting.
func newQueryServiceMock(t *testing.T) *mocks.QueryService {
	qs := &mocks.QueryService{}
	t.Cleanup(func() { qs.AssertExpectations(t) })
	return qs
}

// asSeq2 returns the result of a query service call that streams the given chunks.
func asSeq2[T any](chunks ...T) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		for _, chunk := range chunks {
			if !yield(chunk, nil) {
				return
			}
		}
	}
}

// chunksOf returns one chunk for each of the given traces.
func chunksOf(traces ...ptrace.Traces) []tracestore.TraceChunk {
	chunks := make([]tracestore.TraceChunk, len(traces))
	for i, spans := range traces {
		chunks[i] = tracestore.TraceChunk{TraceID: jptrace.GetTraceID(spans), Spans: spans}
	}
	return chunks
}

// asFailedSeq2 returns the result of a query service call that fails with err.
func asFailedSeq2[T any](err error) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		yield(zero, err)
	}
}

// serveFindTraces makes FindTraces answer for the rest of the test, which the query service refuses by default.
func serveFindTraces(t *testing.T) {
	testutils.SetFeatureGate(t, querysvc.DisableFindTracesGate, false)
}

// mockFindTraces makes the search of qs for query find the given trace IDs, and makes the request to qs for the traces
// with these IDs return the given traces. The request is expected only when the search finds an ID, because
// querysvc.FindTraces loads nothing otherwise.
func mockFindTraces(t *testing.T, qs *mocks.QueryService, query any, ids []pcommon.TraceID, traces ...ptrace.Traces) {
	serveFindTraces(t)
	foundIDs := make([]tracestore.FoundTraceID, len(ids))
	requested := make([]tracestore.GetTraceParams, len(ids))
	for i, id := range ids {
		foundIDs[i] = tracestore.FoundTraceID{TraceID: id}
		requested[i] = tracestore.GetTraceParams{TraceID: id}
	}
	qs.On("FindTraceIDs", matchContext, query).
		Return(asSeq2(querysvc.PageChunk[[]tracestore.FoundTraceID]{Results: foundIDs})).Once()
	if len(ids) == 0 {
		return
	}
	qs.On("GetTraces", matchContext, querysvc.GetTraceParams{TraceIDs: requested}).
		Return(asSeq2(chunksOf(traces...))).Once()
}

type testGateway struct {
	qs     *mocks.QueryService
	url    string
	router *http.ServeMux
	// used to set a tenancy header when executing requests
	setupRequest func(*http.Request)
}

func (gw *testGateway) execRequest(t *testing.T, url string) ([]byte, int) {
	req, err := http.NewRequest(http.MethodGet, gw.url+url, http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	gw.setupRequest(req)
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	return body, response.StatusCode
}

func (*testGateway) verifySnapshot(t *testing.T, body []byte) []byte {
	// reformat JSON body with indentation, to make diffing easier
	var data any
	require.NoError(t, json.Unmarshal(body, &data), "response: %s", string(body))
	body, err := json.MarshalIndent(data, "", "  ")
	require.NoError(t, err)

	testName := path.Base(t.Name())
	snapshotFile := filepath.Join(snapshotLocation, testName+".json")
	if regenerateSnapshots {
		os.WriteFile(snapshotFile, body, 0o644)
	}
	snapshot, err := os.ReadFile(snapshotFile)
	require.NoError(t, err)
	assert.Equal(t, strings.TrimRight(string(snapshot), "\n"), string(body), "comparing against stored snapshot. Use REGENERATE_SNAPSHOTS=true to rebuild snapshots.")
	return body
}

func parseResponse(t *testing.T, body []byte, obj gogoproto.Message) {
	require.NoError(t, gogojsonpb.Unmarshal(bytes.NewBuffer(body), obj))
}

func makeTestTrace() ptrace.Traces {
	trace := ptrace.NewTraces()
	resources := trace.ResourceSpans().AppendEmpty()
	scopes := resources.ScopeSpans().AppendEmpty()

	spanA := scopes.Spans().AppendEmpty()
	spanA.SetName("foobar")
	spanA.SetTraceID(traceID)
	spanA.SetSpanID(pcommon.SpanID([8]byte{0, 0, 0, 0, 0, 0, 0, 2}))
	spanA.SetKind(ptrace.SpanKindServer)
	spanA.Status().SetCode(ptrace.StatusCodeError)

	return trace
}

func runGatewayTests(
	t *testing.T,
	basePath string,
	setupRequest func(*http.Request),
) {
	gw := setupHTTPGateway(t, basePath)
	gw.setupRequest = setupRequest
	t.Run("GetServices", gw.runGatewayGetServices)
	t.Run("GetOperations", gw.runGatewayGetOperations)
	t.Run("GetCapabilities", gw.runGatewayGetCapabilities)
	t.Run("GetTrace", gw.runGatewayGetTrace)
	t.Run("FindTraces", gw.runGatewayFindTraces)
	t.Run("FindTraceSummaries", gw.runGatewayFindTraceSummaries)
	t.Run("FindSpans", gw.runGatewayFindSpans)
}

func (gw *testGateway) runGatewayGetServices(t *testing.T) {
	gw.qs.On("GetServices", matchContext).Return([]string{"foo"}, nil).Once()

	body, statusCode := gw.execRequest(t, "/api/v3/services")
	require.Equal(t, http.StatusOK, statusCode)
	body = gw.verifySnapshot(t, body)

	var response api_v3.GetServicesResponse
	parseResponse(t, body, &response)
	assert.Equal(t, []string{"foo"}, response.Services)
}

// runGatewayGetCapabilities runs against a query service that declares nothing; TestHTTPGatewayGetCapabilities pins the
// JSON shape of a full declaration.
func (gw *testGateway) runGatewayGetCapabilities(t *testing.T) {
	gw.qs.On("SearchCapabilities", matchContext).Return(tracestore.SearchCapabilities{}, nil).Once()

	body, statusCode := gw.execRequest(t, "/api/v3/capabilities")
	require.Equal(t, http.StatusOK, statusCode)

	var response api_v3.GetCapabilitiesResponse
	parseResponse(t, body, &response)
	assert.Equal(t, &api_v3.SearchCapabilities{}, response.GetSearch())
}

func (gw *testGateway) runGatewayGetOperations(t *testing.T) {
	qp := tracestore.OperationQueryParams{ServiceName: "foo", SpanKind: "server"}
	gw.qs.
		On("GetOperations", matchContext, qp).
		Return([]tracestore.Operation{{Name: "get_users", SpanKind: "server"}}, nil).Once()

	body, statusCode := gw.execRequest(t, "/api/v3/operations?service=foo&spanKind=server")
	require.Equal(t, http.StatusOK, statusCode)
	body = gw.verifySnapshot(t, body)

	var response api_v3.GetOperationsResponse
	parseResponse(t, body, &response)
	require.Len(t, response.Operations, 1)
	assert.Equal(t, "get_users", response.Operations[0].Name)
	assert.Equal(t, "server", response.Operations[0].SpanKind)
}

func (gw *testGateway) runGatewayGetTrace(t *testing.T) {
	query := querysvc.GetTraceParams{TraceIDs: []tracestore.GetTraceParams{{TraceID: traceID}}}
	gw.qs.
		On("GetTraces", matchContext, query).
		Return(asSeq2(chunksOf(makeTestTrace()))).Once()
	gw.verifyGetTraces(t, "/api/v3/traces/1", traceID)
}

func (gw *testGateway) runGatewayFindTraces(t *testing.T) {
	q, qp := mockHTTPFindQueries()
	mockFindTraces(t, gw.qs, qp, []pcommon.TraceID{traceID}, makeTestTrace())
	gw.verifyGetTraces(t, "/api/v3/traces?"+q.Encode(), traceID)
}

func (gw *testGateway) runGatewayFindTraceSummaries(t *testing.T) {
	q, qp := mockHTTPFindQueries()

	// The summary has fixed timestamps so the snapshot is stable.
	summary := tracestore.TraceSummary{
		TraceID:           traceID,
		RootServiceName:   "frontend",
		RootOperationName: "HTTP GET /",
		MinStartTime:      time.Unix(1000, 0),
		MaxEndTime:        time.Unix(1001, 0),
		SpanCount:         2,
		ErrorSpanCount:    1,
		Services: []tracestore.ServiceSummary{
			{
				Name:           "frontend",
				SpanCount:      2,
				ErrorSpanCount: 1,
			},
		},
	}

	gw.qs.On("FindTraceSummaries", matchContext, qp).
		Return(asSeq2(querysvc.PageChunk[[]tracestore.TraceSummary]{
			Results: []tracestore.TraceSummary{summary},
		})).Once()

	body, statusCode := gw.execRequest(t, "/api/v3/trace-summaries?"+q.Encode())
	require.Equal(t, http.StatusOK, statusCode, "response=%s", string(body))
	gw.verifySnapshot(t, body)
}

func (gw *testGateway) runGatewayFindSpans(t *testing.T) {
	q, qp := mockHTTPFindSpansQuery()
	gw.qs.
		On("FindSpans", matchContext, qp).
		Return(asSeq2(tracestore.PageChunk[ptrace.Traces]{Results: makeTestTrace()})).Once()

	body, statusCode := gw.execRequest(t, "/api/v3/spans?"+q.Encode())
	require.Equal(t, http.StatusOK, statusCode, "response=%s", string(body))
	body = gw.verifySnapshot(t, body)

	// RFC 0018 §6.1: FindSpans has no proto message typed to carry it as GRPCGatewayWrapper.Result
	// does for the trace endpoints, so the buffered response is wrapped at the JSON level.
	var wrapper struct {
		Result json.RawMessage `json:"result"`
	}
	require.NoError(t, json.Unmarshal(body, &wrapper))
	var resp api_v3.FindSpansResponse
	require.NoError(t, gogojsonpb.Unmarshal(bytes.NewReader(wrapper.Result), &resp))
	assert.Equal(t, 1, resp.GetSpans().ToTraces().SpanCount())
}

func (gw *testGateway) verifyGetTraces(t *testing.T, url string, expectedTraceID pcommon.TraceID) {
	body, statusCode := gw.execRequest(t, url)
	require.Equal(t, http.StatusOK, statusCode, "response=%s", string(body))
	body = gw.verifySnapshot(t, body)

	var response api_v3.GRPCGatewayWrapper
	parseResponse(t, body, &response)
	td := response.Result.ToTraces()
	assert.Equal(t, 1, td.SpanCount())
	traceID := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID()
	assert.Equal(t, expectedTraceID.String(), traceID.String())
}
