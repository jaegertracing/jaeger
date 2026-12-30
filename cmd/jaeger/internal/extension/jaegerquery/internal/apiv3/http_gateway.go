// Copyright (c) 2023 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/gogo/protobuf/proto"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/components/extension/jaegerquery/queryinterceptor"
	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
)

const (
	routeGetTrace        = "/api/v3/traces/{" + paramTraceID + "}"
	routeFindTraces      = "/api/v3/traces"
	routeFindSummaries   = "/api/v3/trace-summaries"
	routeFindSpans       = "/api/v3/spans"
	routeGetServices     = "/api/v3/services"
	routeGetOperations   = "/api/v3/operations"
	routeCapabilities    = "/api/v3/capabilities"
	routeGetDependencies = "/api/v3/dependencies"
)

// DependencyQueryConfig bounds requests to GET /api/v3/dependencies.
type DependencyQueryConfig struct {
	MaxLookback time.Duration `mapstructure:"max_lookback"`
	MaxResults  int           `mapstructure:"max_results"`
}

func DefaultDependencyQueryConfig() DependencyQueryConfig {
	return DependencyQueryConfig{
		MaxLookback: 30 * 24 * time.Hour,
		MaxResults:  10_000,
	}
}

func (c DependencyQueryConfig) Validate() error {
	if c.MaxLookback <= 0 {
		return errors.New("max_lookback must be positive")
	}
	if c.MaxResults <= 0 {
		return errors.New("max_results must be positive")
	}
	return nil
}

// HTTPGateway exposes APIv3 HTTP endpoints.
type HTTPGateway struct {
	QueryService    QueryService
	Logger          *zap.Logger
	Tracer          trace.TracerProvider
	BasePath        string
	DependencyQuery DependencyQueryConfig
}

// httpRouter is an interface and not *http.ServeMux because the server registers these routes
// through a wrapper that limits the duration of their requests.
type httpRouter interface {
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// backendFailureStatus decides from the context and not from the error of the storage, because
// a storage client can time out by itself while the request still has time.
func backendFailureStatus(ctx context.Context) int {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	return http.StatusInternalServerError
}

// RegisterRoutes registers HTTP endpoints for APIv3 into provided mux.
func (h *HTTPGateway) RegisterRoutes(router httpRouter) {
	h.addRoute(router, h.getTrace, routeGetTrace, http.MethodGet)
	h.addRoute(router, h.findTraces, routeFindTraces, http.MethodGet)
	h.addRoute(router, h.findTraceSummaries, routeFindSummaries, http.MethodGet)
	h.addRoute(router, h.findSpans, routeFindSpans, http.MethodGet)
	h.addRoute(router, h.getServices, routeGetServices, http.MethodGet)
	h.addRoute(router, h.getOperations, routeGetOperations, http.MethodGet)
	h.addRoute(router, h.getCapabilities, routeCapabilities, http.MethodGet)
	h.addRoute(router, h.getDependencies, routeGetDependencies, http.MethodGet)
}

// addRoute adds a new endpoint to the router with given path and handler function.
func (h *HTTPGateway) addRoute(
	router httpRouter,
	f func(http.ResponseWriter, *http.Request),
	route string,
	method string,
) {
	if h.BasePath != "" && h.BasePath != "/" {
		route = h.BasePath + route
	}
	pattern := method + " " + route
	router.HandleFunc(pattern, f)
}

// tryHandleError checks if the passed error is not nil and handles it by writing
// an error response to the client. Otherwise it returns false.
func (h *HTTPGateway) tryHandleError(w http.ResponseWriter, err error, statusCode int) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, spanstore.ErrTraceNotFound) {
		statusCode = http.StatusNotFound
	}
	if errors.Is(err, errors.ErrUnsupported) {
		// The query is well formed, but this deployment's storage cannot serve it.
		statusCode = http.StatusNotImplemented
	} else if errors.Is(err, tracestore.ErrInvalidQuery) {
		statusCode = http.StatusBadRequest
	}
	if errors.Is(err, queryinterceptor.ErrAccessDenied) {
		statusCode = http.StatusForbidden
	}
	if statusCode == http.StatusInternalServerError || statusCode == http.StatusGatewayTimeout {
		h.Logger.Error("HTTP handler, "+http.StatusText(statusCode), zap.Error(err))
	}
	errorResponse := api_v3.GRPCGatewayError{
		Error: &api_v3.GRPCGatewayError_GRPCGatewayErrorDetails{
			HttpCode: int32(statusCode),
			Message:  err.Error(),
		},
	}
	resp, _ := json.Marshal(&errorResponse)
	http.Error(w, string(resp), statusCode)
	return true
}

// tryParamError is similar to tryHandleError but specifically for reporting malformed params.
func (h *HTTPGateway) tryParamError(w http.ResponseWriter, err error, paramName string) bool {
	if err == nil {
		return false
	}
	return h.tryHandleError(w, fmt.Errorf("malformed parameter %s: %w", paramName, err), http.StatusBadRequest)
}

func (h *HTTPGateway) returnTrace(td ptrace.Traces, w http.ResponseWriter, r *http.Request) {
	tracesData := jptrace.TracesData(td)
	response := &api_v3.GRPCGatewayWrapper{
		Result: &tracesData,
	}
	h.marshalResponse(response, w, r)
}

func (h *HTTPGateway) returnTraces(traces []ptrace.Traces, err error, w http.ResponseWriter, r *http.Request) {
	if h.tryHandleError(w, err, backendFailureStatus(r.Context())) {
		return
	}
	if len(traces) == 0 {
		errorResponse := api_v3.GRPCGatewayError{
			Error: &api_v3.GRPCGatewayError_GRPCGatewayErrorDetails{
				HttpCode: http.StatusNotFound,
				Message:  "No traces found",
			},
		}
		resp, _ := json.Marshal(&errorResponse)
		http.Error(w, string(resp), http.StatusNotFound)
		return
	}
	// TODO: the response should be streamed back to the client
	// https://github.com/jaegertracing/jaeger/issues/6467
	combinedTrace := ptrace.NewTraces()
	for _, t := range traces {
		resources := t.ResourceSpans()
		for i := 0; i < resources.Len(); i++ {
			resource := resources.At(i)
			resource.CopyTo(combinedTrace.ResourceSpans().AppendEmpty())
		}
	}
	h.returnTrace(combinedTrace, w, r)
}

const paramPrettyPrint = "prettyPrint"

// writeJSON writes the output of marshal, indented as the v1 HTTP API does when prettyPrint is
// set to anything but "false". jsonpb.Marshaler.Indent is not enough: TracesData marshals itself.
func writeJSON(w http.ResponseWriter, r *http.Request, marshal func(io.Writer)) {
	w.Header().Set("Content-Type", "application/json")
	if v := r.URL.Query().Get(paramPrettyPrint); v == "" || v == "false" {
		marshal(w)
		return
	}
	var compact, indented bytes.Buffer
	marshal(&compact)
	out := compact.Bytes()
	if err := json.Indent(&indented, out, "", "    "); err == nil {
		out = indented.Bytes()
	}
	_, _ = w.Write(out)
}

func (*HTTPGateway) marshalResponse(response proto.Message, w http.ResponseWriter, r *http.Request) {
	writeJSON(w, r, func(out io.Writer) {
		_ = new(jsonpb.Marshaler).Marshal(out, response)
	})
}

// marshalResultWrappedResponse writes response as jsonpb, wrapped in {"result": …} at the JSON
// level rather than the proto level: unlike the trace endpoints, whose GRPCGatewayWrapper types
// its result field as TracesData, there is no proto message typed to carry this RPC's response
// as a wrapped result, so the envelope is applied to the marshaled bytes directly (RFC 0018 §6.1).
func (*HTTPGateway) marshalResultWrappedResponse(response proto.Message, w http.ResponseWriter, r *http.Request) {
	writeJSON(w, r, func(out io.Writer) {
		_, _ = io.WriteString(out, `{"result":`)
		_ = new(jsonpb.Marshaler).Marshal(out, response)
		_, _ = io.WriteString(out, `}`)
	})
}

func (h *HTTPGateway) getTrace(w http.ResponseWriter, r *http.Request) {
	traceIDVar := r.PathValue(paramTraceID)
	traceID, err := TraceIDFromString(traceIDVar)
	if h.tryParamError(w, err, paramTraceID) {
		return
	}
	request := querysvc.GetTraceParams{
		TraceIDs: []tracestore.GetTraceParams{
			{
				TraceID: v1adapter.FromV1TraceID(traceID),
			},
		},
	}
	q := r.URL.Query()
	if startTime, paramName := getQueryParam(q, paramStartTime, paramStartTimeDeprecated); startTime != "" {
		timeParsed, err := parseTimeQueryParam(startTime, paramName)
		if h.tryHandleError(w, err, http.StatusBadRequest) {
			return
		}
		request.TraceIDs[0].Start = timeParsed.UTC()
	}
	if endTime, paramName := getQueryParam(q, paramEndTime, paramEndTimeDeprecated); endTime != "" {
		timeParsed, err := parseTimeQueryParam(endTime, paramName)
		if h.tryHandleError(w, err, http.StatusBadRequest) {
			return
		}
		request.TraceIDs[0].End = timeParsed.UTC()
	}
	if rawStr, paramName := getQueryParam(q, paramRawTraces, paramRawTracesDeprecated); rawStr != "" {
		rawTraces, err := strconv.ParseBool(rawStr)
		if h.tryParamError(w, err, paramName) {
			return
		}
		request.RawTraces = rawTraces
	}
	getTracesIter := h.QueryService.GetTraces(r.Context(), request)
	trc, err := jiter.FlattenWithErrors(getTracesIter)
	h.returnTraces(trc, err, w, r)
}

func (h *HTTPGateway) findTraces(w http.ResponseWriter, r *http.Request) {
	queryParams, err := parseFindTracesQuery(r.URL.Query())
	if h.tryHandleError(w, err, http.StatusBadRequest) {
		return
	}

	findTracesIter := querysvc.FindTraces(r.Context(), h.QueryService, *queryParams)
	traces, err := jiter.FlattenWithErrors(findTracesIter)
	h.returnTraces(traces, err, w, r)
}

func (h *HTTPGateway) findTraceSummaries(w http.ResponseWriter, r *http.Request) {
	queryParams, err := parseFindTracesQuery(r.URL.Query())
	if h.tryHandleError(w, err, http.StatusBadRequest) {
		return
	}
	// Summaries always use adjusted, aggregated data; raw_traces has no effect here.
	queryParams.RawTraces = false
	ctx := r.Context()
	summariesIter := h.QueryService.FindTraceSummaries(ctx, *queryParams)
	var summaries []tracestore.TraceSummary
	var nextPageToken string
	for chunk, err := range summariesIter {
		if h.tryHandleError(w, err, backendFailureStatus(ctx)) {
			return
		}
		summaries = append(summaries, chunk.Results...)
		nextPageToken = chunk.NextPageToken
	}
	h.marshalResponse(&api_v3.FindTraceSummariesResponse{
		Summaries:     toProtoTraceSummaries(summaries),
		NextPageToken: nextPageToken,
	}, w, r)
}

func (h *HTTPGateway) findSpans(w http.ResponseWriter, r *http.Request) {
	queryParams, err := parseFindSpansQuery(r.URL.Query())
	if h.tryHandleError(w, err, http.StatusBadRequest) {
		return
	}

	ctx := r.Context()
	spansIter := h.QueryService.FindSpans(ctx, *queryParams)
	// TODO: the response should be streamed back to the client
	// https://github.com/jaegertracing/jaeger/issues/6467
	combined := ptrace.NewTraces()
	var nextPageToken string
	for chunk, err := range spansIter {
		if h.tryHandleError(w, err, backendFailureStatus(ctx)) {
			return
		}
		jptrace.MergeTraces(combined, chunk.Results)
		nextPageToken = string(chunk.NextPageToken)
	}
	tracesData := jptrace.TracesData(combined)
	h.marshalResultWrappedResponse(&api_v3.FindSpansResponse{
		Spans:         &tracesData,
		NextPageToken: nextPageToken,
	}, w, r)
}

func (h *HTTPGateway) getServices(w http.ResponseWriter, r *http.Request) {
	services, err := h.QueryService.GetServices(r.Context())
	if h.tryHandleError(w, err, backendFailureStatus(r.Context())) {
		return
	}
	if services == nil {
		services = []string{}
	}
	h.marshalResponse(&api_v3.GetServicesResponse{
		Services: services,
	}, w, r)
}

func (h *HTTPGateway) getOperations(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	spanKind, _ := getQueryParam(q, paramSpanKind, paramSpanKindDeprecated)
	queryParams := tracestore.OperationQueryParams{
		ServiceName: q.Get("service"),
		SpanKind:    spanKind,
	}
	operations, err := h.QueryService.GetOperations(r.Context(), queryParams)
	if h.tryHandleError(w, err, backendFailureStatus(r.Context())) {
		return
	}
	apiOperations := make([]*api_v3.Operation, len(operations))
	for i := range operations {
		spanKind := operations[i].SpanKind
		if spanKind == "" {
			spanKind = string(model.SpanKindInternal)
		}
		apiOperations[i] = &api_v3.Operation{
			Name:     operations[i].Name,
			SpanKind: spanKind,
		}
	}
	h.marshalResponse(&api_v3.GetOperationsResponse{Operations: apiOperations}, w, r)
}

// TraceIDFromString parses a trace ID from either a hex string or a base64 string.
// It supports both standard and URL-safe base64, with or without padding.
func TraceIDFromString(s string) (model.TraceID, error) {
	traceID, err := model.TraceIDFromString(s)
	if err == nil {
		return traceID, nil
	}
	// 128-bit trace ID = 24 base64 chars with padding, 22 without.
	if len(s) > 24 {
		return model.TraceID{}, err
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.URLEncoding,
		base64.RawStdEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if b, b64Err := enc.DecodeString(s); b64Err == nil {
			return model.TraceIDFromBytes(b)
		}
	}
	return model.TraceID{}, err
}

// getCapabilities serves GET /api/v3/capabilities, the HTTP binding of
// api_v3.Capabilities.GetCapabilities. A reader that cannot report answers 501 through
// tryHandleError, since its error wraps errors.ErrUnsupported.
func (h *HTTPGateway) getCapabilities(w http.ResponseWriter, r *http.Request) {
	caps, err := h.QueryService.SearchCapabilities(r.Context())
	if h.tryHandleError(w, err, backendFailureStatus(r.Context())) {
		return
	}
	h.marshalResponse(&api_v3.GetCapabilitiesResponse{Search: toSearchCapabilities(caps)}, w, r)
}

// getDependencies serves GET /api/v3/dependencies, the HTTP counterpart of the
// GetDependencies RPC. Both startTime and endTime are required RFC3339Nano
// timestamps; endTime must be strictly after startTime.
func (h *HTTPGateway) getDependencies(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	startTime, err := parseTimeQueryParam(q.Get(paramStartTime), paramStartTime)
	if h.tryHandleError(w, err, http.StatusBadRequest) {
		return
	}

	endTime, err := parseTimeQueryParam(q.Get(paramEndTime), paramEndTime)
	if h.tryHandleError(w, err, http.StatusBadRequest) {
		return
	}

	if startTime.IsZero() {
		h.tryHandleError(w, fmt.Errorf("parameter %s is required", paramStartTime), http.StatusBadRequest)
		return
	}

	if endTime.IsZero() {
		h.tryHandleError(w, fmt.Errorf("parameter %s is required", paramEndTime), http.StatusBadRequest)
		return
	}

	if !endTime.After(startTime) {
		h.tryHandleError(w, fmt.Errorf("parameter %s must be after %s", paramEndTime, paramStartTime), http.StatusBadRequest)
		return
	}

	// Compare timestamps before subtracting: Time.Sub saturates for ranges
	// that cannot be represented by a time.Duration.
	if startTime.Before(endTime.Add(-h.DependencyQuery.MaxLookback)) {
		h.tryHandleError(w, fmt.Errorf("time range exceeds max_lookback of %s", h.DependencyQuery.MaxLookback), http.StatusBadRequest)
		return
	}

	deps, err := h.QueryService.GetDependencies(r.Context(), endTime, endTime.Sub(startTime))
	if h.tryHandleError(w, err, backendFailureStatus(r.Context())) {
		return
	}
	if len(deps) > h.DependencyQuery.MaxResults {
		h.tryHandleError(w, fmt.Errorf("dependency count exceeds max_results of %d; narrow the time range", h.DependencyQuery.MaxResults), http.StatusBadRequest)
		return
	}

	h.marshalResponse(dependenciesResponse(deps), w, r)
}
