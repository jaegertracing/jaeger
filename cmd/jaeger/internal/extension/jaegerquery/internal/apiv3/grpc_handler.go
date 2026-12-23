// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"context"
	"errors"
	"fmt"
	"iter"

	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/components/extension/jaegerquery/queryinterceptor"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	expressionproto "github.com/jaegertracing/jaeger/internal/proto/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
)

// errorInfoDomain is the ErrorInfo domain under which the API v3 server marks ordering and
// pagination refusals, so a client can tell them apart from other InvalidArgument answers.
const errorInfoDomain = "jaeger.api_v3"

// disableFindTracesGate retires FindTraces, which returns whole traces for a search and
// cannot page them. It is off by default, so that an upgrade changes nothing until an
// operator enables it.
var disableFindTracesGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.query.disableFindTraces",
	featuregate.StageAlpha,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription(
		"When enabled, the jaeger_query extension does not serve FindTraces of "+
			"jaeger.api_v3.QueryService: the gRPC call fails with the status Unimplemented "+
			"and the HTTP endpoint GET /api/v3/traces answers 501. A client searches for "+
			"trace summaries or for spans instead, and then requests the traces by ID.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/pull/10618"),
)

var errFindTracesDisabled = errors.New("FindTraces is disabled by the feature gate " +
	disableFindTracesGate.ID() + "; search for trace summaries or spans and request the traces by ID")

// Handler implements api_v3.QueryServiceServer
type Handler struct {
	api_v3.UnimplementedQueryServiceServer
	QueryService QueryService
}

// remove me
var _ api_v3.QueryServiceServer = (*Handler)(nil)

// GetTrace implements api_v3.QueryServiceServer's GetTrace
func (h *Handler) GetTrace(request *api_v3.GetTraceRequest, stream api_v3.QueryService_GetTraceServer) error {
	traceID, err := model.TraceIDFromString(request.GetTraceId())
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "malformed trace ID: %v", err)
	}

	query := querysvc.GetTraceParams{
		TraceIDs: []tracestore.GetTraceParams{
			{
				TraceID: v1adapter.FromV1TraceID(traceID),
				Start:   request.GetStartTime(),
				End:     request.GetEndTime(),
			},
		},
		RawTraces: request.GetRawTraces(),
	}
	getTracesIter := h.QueryService.GetTraces(stream.Context(), query)
	traceFound := false
	err = receiveTraces(getTracesIter, func(data *jptrace.TracesData) error {
		traceFound = true
		return stream.Send(data)
	})
	if err != nil {
		return err
	}
	if !traceFound {
		return status.Error(codes.NotFound, "trace not found")
	}
	return nil
}

// FindTraces implements api_v3.QueryServiceServer's FindTraces
func (h *Handler) FindTraces(request *api_v3.FindTracesRequest, stream api_v3.QueryService_FindTracesServer) error {
	if disableFindTracesGate.IsEnabled() {
		return status.Error(codes.Unimplemented, errFindTracesDisabled.Error())
	}
	return h.internalFindTraces(stream.Context(), request, stream.Send)
}

// separated for testing
func (h *Handler) internalFindTraces(
	ctx context.Context,
	request *api_v3.FindTracesRequest,
	streamSend func(*jptrace.TracesData) error,
) error {
	queryParams, err := traceQueryParams(request.GetQuery())
	if err != nil {
		return asStatusError(err)
	}
	queryParams.RawTraces = request.GetQuery().GetRawTraces()
	findTracesIter := querysvc.FindTraces(ctx, h.QueryService, queryParams)
	return receiveTraces(findTracesIter, streamSend)
}

// traceQueryParams translates a proto TraceQueryParameters into the query service's shape.
// What the query must satisfy is the query service's decision, so nothing is checked here
// beyond what the translation itself needs.
func traceQueryParams(query *api_v3.TraceQueryParameters) (querysvc.TraceQueryParams, error) {
	if query == nil {
		return querysvc.TraceQueryParams{}, status.Error(codes.InvalidArgument, "missing query")
	}
	depth := query.GetSearchDepth()
	if depth < 0 || depth > int32(tracestore.MaxSearchDepth) {
		return querysvc.TraceQueryParams{}, fmt.Errorf("%w: search depth must be in [0, %d]", tracestore.ErrInvalidQuery, tracestore.MaxSearchDepth)
	}
	searchDepth := uint32(depth)
	queryParams := querysvc.TraceQueryParams{
		ServiceName:   query.GetServiceName(),
		OperationName: query.GetOperationName(),
		Attributes:    jptrace.PlainMapToPcommonMap(query.GetAttributes()),
		SearchDepth:   searchDepth,
		StartTimeMin:  query.GetStartTimeMin(),
		StartTimeMax:  query.GetStartTimeMax(),
		DurationMin:   query.GetDurationMin(),
		DurationMax:   query.GetDurationMax(),
	}
	if protoFilter := query.GetFilter(); protoFilter != nil {
		filter, err := expressionproto.CallFromProto(protoFilter)
		if err != nil {
			return querysvc.TraceQueryParams{}, fmt.Errorf("%w: %w", tracestore.ErrInvalidQuery, err)
		}
		queryParams.Filter = filter
	}
	if pagination := query.GetPagination(); pagination != nil {
		queryParams.Pagination = &querysvc.Pagination{
			PageSize:  pagination.GetPageSize(),
			PageToken: pagination.GetPageToken(),
		}
	}
	return queryParams, nil
}

// FindSpans implements api_v3.QueryServiceServer's FindSpans
func (h *Handler) FindSpans(request *api_v3.FindSpansRequest, stream api_v3.QueryService_FindSpansServer) error {
	queryParams, err := spanQueryParams(request.GetQuery())
	if err != nil {
		return asStatusError(err)
	}

	for chunk, err := range h.QueryService.FindSpans(stream.Context(), queryParams) {
		if err != nil {
			return asStatusError(err)
		}
		spans := jptrace.TracesData(chunk.Results)
		response := &api_v3.FindSpansResponse{
			Spans:         &spans,
			NextPageToken: string(chunk.NextPageToken),
		}
		if err := stream.Send(response); err != nil {
			return status.Errorf(codes.Internal, "failed to send response stream chunk to client: %v", err)
		}
	}
	return nil
}

// spanQueryParams translates a proto SpanQueryParameters into the query service's shape. What
// the query must satisfy is the query service's decision (prepareSpanSearchQuery), so nothing is
// checked here beyond what the translation itself needs — including whether Pagination is
// acceptable at all: it is decoded here because decoding is translation, but the query service
// is where it is refused.
func spanQueryParams(query *api_v3.SpanQueryParameters) (querysvc.SpanQueryParams, error) {
	if query == nil {
		return querysvc.SpanQueryParams{}, status.Error(codes.InvalidArgument, "missing query")
	}
	queryParams := querysvc.SpanQueryParams{
		StartTimeMin: query.GetStartTimeMin(),
		StartTimeMax: query.GetStartTimeMax(),
	}
	if protoFilter := query.GetFilter(); protoFilter != nil {
		filter, err := expressionproto.CallFromProto(protoFilter)
		if err != nil {
			return querysvc.SpanQueryParams{}, fmt.Errorf("%w: %w", tracestore.ErrInvalidQuery, err)
		}
		queryParams.Filter = filter
	}
	order, err := tracestore.SpanOrderFromProto(query.GetOrderBy())
	if err != nil {
		return querysvc.SpanQueryParams{}, fmt.Errorf("%w: %w", tracestore.ErrSpanOrderInvalid, err)
	}
	queryParams.OrderBy = order
	if pagination := query.GetPagination(); pagination != nil {
		queryParams.Pagination = querysvc.Pagination{
			PageSize:  pagination.GetPageSize(),
			PageToken: pagination.GetPageToken(),
		}
	}
	return queryParams, nil
}

// FindTraceSummaries implements api_v3.QueryServiceServer's FindTraceSummaries
func (h *Handler) FindTraceSummaries(request *api_v3.FindTraceSummariesRequest, stream api_v3.QueryService_FindTraceSummariesServer) error {
	queryParams, err := traceQueryParams(request.GetQuery())
	if err != nil {
		return asStatusError(err)
	}

	for chunk, err := range h.QueryService.FindTraceSummaries(stream.Context(), queryParams) {
		if err != nil {
			return asStatusError(err)
		}
		response := &api_v3.FindTraceSummariesResponse{
			Summaries:     toProtoTraceSummaries(chunk.Results),
			NextPageToken: chunk.NextPageToken,
		}
		if err := stream.Send(response); err != nil {
			return status.Errorf(codes.Internal, "failed to send response stream chunk to client: %v", err)
		}
	}
	return nil
}

func toProtoTraceSummaries(summaries []tracestore.TraceSummary) []*api_v3.TraceSummary {
	out := make([]*api_v3.TraceSummary, len(summaries))
	for i := range summaries {
		s := &summaries[i]
		svcs := make([]*api_v3.ServiceSummary, len(s.Services))
		for j := range s.Services {
			ss := &s.Services[j]
			svcs[j] = &api_v3.ServiceSummary{
				Name:           ss.Name,
				SpanCount:      int32(ss.SpanCount),      //nolint:gosec // G115
				ErrorSpanCount: int32(ss.ErrorSpanCount), //nolint:gosec // G115
			}
		}
		out[i] = &api_v3.TraceSummary{
			TraceId:              s.TraceID.String(),
			RootServiceName:      s.RootServiceName,
			RootOperationName:    s.RootOperationName,
			MinStartTimeUnixNano: jptrace.TimeToUnixNano(s.MinStartTime),
			MaxEndTimeUnixNano:   jptrace.TimeToUnixNano(s.MaxEndTime),
			SpanCount:            int32(s.SpanCount),       //nolint:gosec // G115
			ErrorSpanCount:       int32(s.ErrorSpanCount),  //nolint:gosec // G115
			OrphanSpanCount:      int32(s.OrphanSpanCount), //nolint:gosec // G115
			Services:             svcs,
		}
	}
	return out
}

// GetServices implements api_v3.QueryServiceServer's GetServices
func (h *Handler) GetServices(ctx context.Context, _ *api_v3.GetServicesRequest) (*api_v3.GetServicesResponse, error) {
	services, err := h.QueryService.GetServices(ctx)
	if err != nil {
		return nil, err
	}
	return &api_v3.GetServicesResponse{
		Services: services,
	}, nil
}

// GetOperations implements api_v3.QueryService's GetOperations
func (h *Handler) GetOperations(ctx context.Context, request *api_v3.GetOperationsRequest) (*api_v3.GetOperationsResponse, error) {
	operations, err := h.QueryService.GetOperations(ctx, tracestore.OperationQueryParams{
		ServiceName: request.GetService(),
		SpanKind:    request.GetSpanKind(),
	})
	if err != nil {
		return nil, err
	}
	apiOperations := make([]*api_v3.Operation, len(operations))
	for i := range operations {
		apiOperations[i] = &api_v3.Operation{
			Name:     operations[i].Name,
			SpanKind: operations[i].SpanKind,
		}
	}
	return &api_v3.GetOperationsResponse{
		Operations: apiOperations,
	}, nil
}

// GetDependencies implements api_v3.QueryServiceServer's GetDependencies
func (h *Handler) GetDependencies(ctx context.Context, request *api_v3.GetDependenciesRequest) (*api_v3.DependenciesResponse, error) {
	if request.GetStartTime().IsZero() {
		return nil, status.Error(codes.InvalidArgument, "start_time is required")
	}
	if request.GetEndTime().IsZero() {
		return nil, status.Error(codes.InvalidArgument, "end_time is required")
	}

	startTime := request.GetStartTime()
	endTime := request.GetEndTime()

	if !endTime.After(startTime) {
		return nil, status.Error(codes.InvalidArgument, "end_time must be after start_time")
	}

	lookback := endTime.Sub(startTime)
	deps, err := h.QueryService.GetDependencies(ctx, endTime, lookback)
	if err != nil {
		return nil, err
	}
	links := make([]*api_v3.Dependency, len(deps))
	for i, dep := range deps {
		links[i] = &api_v3.Dependency{
			Parent:    dep.Parent,
			Child:     dep.Child,
			CallCount: dep.CallCount,
		}
	}
	return &api_v3.DependenciesResponse{Dependencies: links}, nil
}

// asStatusError maps a query-service error to a gRPC status code. A malformed query is
// InvalidArgument, and a query this deployment's storage cannot serve is Unimplemented, so a
// caller can tell a mistake from a missing capability; without this either would reach the
// client as Unknown. Typed refusals keep their reason so the client can restore the error
// type. Other errors pass through unchanged.
func asStatusError(err error) error {
	if errors.Is(err, queryinterceptor.ErrAccessDenied) {
		return status.Error(codes.PermissionDenied, err.Error())
	}
	return tracestore.RefusalStatus(err, errorInfoDomain)
}

func receiveTraces(
	seq iter.Seq2[[]ptrace.Traces, error],
	sendFn func(*jptrace.TracesData) error,
) error {
	for traces, err := range seq {
		if err != nil {
			return asStatusError(err)
		}
		for _, trace := range traces {
			tracesData := jptrace.TracesData(trace)
			if err := sendFn(&tracesData); err != nil {
				return status.Error(codes.Internal,
					fmt.Sprintf("failed to send response stream chunk to client: %v", err))
			}
		}
	}
	return nil
}
