// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	expressionproto "github.com/jaegertracing/jaeger/internal/proto/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// errorInfoDomain is the ErrorInfo domain under which the storage server reports reader
// refusals, so the storage client restores only the reasons this server attached.
const errorInfoDomain = "jaeger.storage.v2"

var (
	_ storage.TraceReaderServer      = (*Handler)(nil)
	_ storage.DependencyReaderServer = (*Handler)(nil)
	_ storage.CapabilitiesServer     = (*Handler)(nil)
	_ ptraceotlp.GRPCServer          = (*Handler)(nil)
)

type Handler struct {
	storage.UnimplementedTraceReaderServer
	storage.UnimplementedDependencyReaderServer
	storage.UnimplementedCapabilitiesServer
	ptraceotlp.UnimplementedGRPCServer

	traceReader tracestore.Reader
	traceWriter tracestore.Writer
	depReader   depstore.Reader
}

func NewHandler(
	traceReader tracestore.Reader,
	traceWriter tracestore.Writer,
	depReader depstore.Reader,
) *Handler {
	return &Handler{
		traceReader: traceReader,
		traceWriter: traceWriter,
		depReader:   depReader,
	}
}

func (h *Handler) GetTraces(
	req *storage.GetTracesRequest,
	srv storage.TraceReader_GetTracesServer,
) error {
	traceIDs := make([]tracestore.GetTraceParams, len(req.Query))
	for i, query := range req.Query {
		traceIDs[i] = tracestore.GetTraceParams{
			TraceID: traceIDFromBytes(query.TraceId),
			Start:   query.StartTime,
			End:     query.EndTime,
		}
	}
	return h.sendTraces(traceIDs, srv)
}

func (h *Handler) sendTraces(
	traceIDs []tracestore.GetTraceParams,
	srv grpc.ServerStreamingServer[jptrace.TracesData],
) error {
	for traces, err := range h.traceReader.GetTraces(srv.Context(), traceIDs...) {
		if err != nil {
			return err
		}
		for _, trace := range traces {
			td := jptrace.TracesData(trace)
			err = srv.Send(&td)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *Handler) GetServices(
	ctx context.Context,
	_ *storage.GetServicesRequest,
) (*storage.GetServicesResponse, error) {
	services, err := h.traceReader.GetServices(ctx)
	if err != nil {
		return nil, err
	}
	return &storage.GetServicesResponse{
		Services: services,
	}, nil
}

func (h *Handler) GetOperations(
	ctx context.Context,
	req *storage.GetOperationsRequest,
) (*storage.GetOperationsResponse, error) {
	operations, err := h.traceReader.GetOperations(ctx, tracestore.OperationQueryParams{
		ServiceName: req.Service,
		SpanKind:    req.SpanKind,
	})
	if err != nil {
		return nil, err
	}
	grpcOperations := make([]*storage.Operation, len(operations))
	for i, operation := range operations {
		grpcOperations[i] = &storage.Operation{
			Name:     operation.Name,
			SpanKind: operation.SpanKind,
		}
	}
	return &storage.GetOperationsResponse{
		Operations: grpcOperations,
	}, nil
}

// FindTraces answers the deprecated FindTraces rpc for a Jaeger client that still calls it.
// It searches for trace IDs and loads those traces by ID, so that the storage reader needs no
// search that returns whole traces.
func (h *Handler) FindTraces(
	req *storage.FindTracesRequest,
	srv storage.TraceReader_FindTracesServer,
) error {
	query, err := h.toTraceQueryParams(req.Query)
	if err != nil {
		return err
	}
	if query.Pagination != nil {
		return readerStatus(tracestore.ErrPaginationUnsupportedByFindTraces)
	}
	for chunk, err := range h.traceReader.FindTraceIDs(srv.Context(), query) {
		if err != nil {
			return readerStatus(err)
		}
		if len(chunk.Results) == 0 {
			continue
		}
		traceIDs := make([]tracestore.GetTraceParams, len(chunk.Results))
		for i, id := range chunk.Results {
			traceIDs[i] = tracestore.GetTraceParams(id)
		}
		if err := h.sendTraces(traceIDs, srv); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) FindSpans(req *storage.FindSpansRequest, srv storage.TraceReader_FindSpansServer) error {
	query, err := toSpanQueryParams(req.GetQuery())
	if err != nil {
		return err
	}
	query = boundSpanQueryParams(query)
	for chunk, err := range h.traceReader.FindSpans(srv.Context(), query) {
		if err != nil {
			return readerStatus(err)
		}
		data := jptrace.TracesData(chunk.Results)
		if err := srv.Send(&storage.FindSpansResponse{Spans: &data, NextPageToken: string(chunk.NextPageToken)}); err != nil {
			return err
		}
	}
	return nil
}

func toSpanQueryParams(wire *storage.SpanQueryParameters) (tracestore.SpanQueryParams, error) {
	if wire == nil {
		return tracestore.SpanQueryParams{}, status.Error(codes.InvalidArgument, "missing query")
	}
	filter, err := expressionproto.CallFromProto(wire.Filter)
	if err != nil {
		return tracestore.SpanQueryParams{}, status.Error(codes.InvalidArgument, err.Error())
	}
	order, err := tracestore.SpanOrderFromProto(wire.OrderBy)
	if err != nil {
		return tracestore.SpanQueryParams{}, status.Error(codes.InvalidArgument, err.Error())
	}
	return tracestore.SpanQueryParams{
		StartTimeMin: wire.StartTimeMin,
		StartTimeMax: wire.StartTimeMax,
		Filter:       filter,
		OrderBy:      order,
		Pagination: tracestore.Pagination{
			PageSize:  wire.GetPagination().GetPageSize(),
			PageToken: tracestore.PageToken(wire.GetPagination().GetPageToken()),
		},
	}, nil
}

// boundSpanQueryParams fills in the default page size and clamps an oversized one, matching the
// bounds the query service applies before dispatching a span search (RFC 0016 §6).
func boundSpanQueryParams(query tracestore.SpanQueryParams) tracestore.SpanQueryParams {
	if query.Pagination.PageSize == 0 {
		query.Pagination.PageSize = tracestore.DefaultPageSize
	}
	query.Pagination.PageSize = min(query.Pagination.PageSize, tracestore.MaxPageSize)
	return query
}

// boundTraceQueryParams applies the page bounds the query service applies to a paginated trace
// search (RFC 0014 §4): a page size is required, cannot be combined with search depth, and is
// clamped to MaxPageSize. Feature gate and capability checks stay with the query service.
func boundTraceQueryParams(query tracestore.TraceQueryParams) (tracestore.TraceQueryParams, error) {
	if query.Pagination == nil {
		return query, nil
	}
	if query.SearchDepth != 0 {
		return query, readerStatus(fmt.Errorf("%w: it cannot be combined with search depth", tracestore.ErrPaginationInvalid))
	}
	if query.Pagination.PageSize == 0 {
		return query, readerStatus(fmt.Errorf("%w: page size is required whenever pagination is present", tracestore.ErrPaginationInvalid))
	}
	query.Pagination.PageSize = min(query.Pagination.PageSize, tracestore.MaxPageSize)
	return query, nil
}

func (h *Handler) FindTraceSummaries(
	req *storage.FindTraceSummariesRequest,
	srv storage.TraceReader_FindTraceSummariesServer,
) error {
	query, err := h.toTraceQueryParams(req.Query)
	if err != nil {
		return err
	}
	query, err = boundTraceQueryParams(query)
	if err != nil {
		return err
	}
	for chunk, err := range h.traceReader.FindTraceSummaries(srv.Context(), query) {
		if err != nil {
			return readerStatus(err)
		}
		batch := make([]*storage.TraceSummary, len(chunk.Results))
		for i := range chunk.Results {
			s := &chunk.Results[i]
			svcs := make([]*storage.ServiceSummary, len(s.Services))
			for j := range s.Services {
				svcs[j] = &storage.ServiceSummary{
					Name:           s.Services[j].Name,
					SpanCount:      int32(s.Services[j].SpanCount),      //nolint:gosec // G115
					ErrorSpanCount: int32(s.Services[j].ErrorSpanCount), //nolint:gosec // G115
				}
			}
			batch[i] = &storage.TraceSummary{
				TraceId:              s.TraceID[:],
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
		response := &storage.FindTraceSummariesResponse{
			Summaries:     batch,
			NextPageToken: string(chunk.NextPageToken),
		}
		if err := srv.Send(response); err != nil {
			return err
		}
	}
	return nil
}

// readerStatus converts a reader refusal into the status tracestore.RefusalStatus defines, in
// this server's ErrorInfo domain, and leaves any other error unchanged.
func readerStatus(err error) error {
	return tracestore.RefusalStatus(err, errorInfoDomain)
}

func (h *Handler) FindTraceIDs(
	ctx context.Context,
	req *storage.FindTraceIDsRequest,
) (*storage.FindTraceIDsResponse, error) {
	foundTraceIDs := []*storage.FoundTraceID{}
	var nextPageToken string
	query, err := h.toTraceQueryParams(req.Query)
	if err != nil {
		return nil, err
	}
	query, err = boundTraceQueryParams(query)
	if err != nil {
		return nil, err
	}
	for chunk, err := range h.traceReader.FindTraceIDs(ctx, query) {
		if err != nil {
			return nil, readerStatus(err)
		}
		for _, traceID := range chunk.Results {
			foundTraceIDs = append(foundTraceIDs, &storage.FoundTraceID{
				TraceId: traceID.TraceID[:],
				Start:   traceID.Start,
				End:     traceID.End,
			})
		}
		nextPageToken = string(chunk.NextPageToken)
	}
	return &storage.FindTraceIDsResponse{
		TraceIds:      foundTraceIDs,
		NextPageToken: nextPageToken,
	}, nil
}

func (h *Handler) Export(ctx context.Context, request ptraceotlp.ExportRequest) (
	ptraceotlp.ExportResponse,
	error,
) {
	err := h.traceWriter.WriteTraces(ctx, sanitizer.Sanitize(request.Traces()))
	if err != nil {
		return ptraceotlp.NewExportResponse(), err
	}
	return ptraceotlp.NewExportResponse(), nil
}

func (h *Handler) GetDependencies(
	ctx context.Context,
	req *storage.GetDependenciesRequest,
) (*storage.GetDependenciesResponse, error) {
	dependencies, err := h.depReader.GetDependencies(ctx, depstore.QueryParameters{
		StartTime: req.StartTime,
		EndTime:   req.EndTime,
	})
	if err != nil {
		return nil, err
	}
	grpcDependencies := make([]*storage.Dependency, len(dependencies))
	for i, dependency := range dependencies {
		grpcDependencies[i] = &storage.Dependency{
			Parent:    dependency.Parent,
			Child:     dependency.Child,
			CallCount: dependency.CallCount,
			Source:    dependency.Source,
		}
	}
	return &storage.GetDependenciesResponse{
		Dependencies: grpcDependencies,
	}, nil
}

func (h *Handler) Register(ss *grpc.Server, hs *health.Server) {
	storage.RegisterTraceReaderServer(ss, h)
	storage.RegisterDependencyReaderServer(ss, h)
	storage.RegisterCapabilitiesServer(ss, h)
	ptraceotlp.RegisterGRPCServer(ss, h)

	hs.SetServingStatus("jaeger.storage.v2.TraceReader", grpc_health_v1.HealthCheckResponse_SERVING)
	hs.SetServingStatus("jaeger.storage.v2.DependencyReader", grpc_health_v1.HealthCheckResponse_SERVING)
	hs.SetServingStatus("jaeger.storage.v2.TraceWriter", grpc_health_v1.HealthCheckResponse_SERVING)
	hs.SetServingStatus("jaeger.storage.v2.Capabilities", grpc_health_v1.HealthCheckResponse_SERVING)
}

// GetCapabilities answers for the reader this handler fronts, so a client can learn what the
// store behind the remote supports. A reader that cannot determine its own capabilities is
// reported as UNIMPLEMENTED, which clients read as "unknown" rather than as a declaration
// that nothing is supported.
func (h *Handler) GetCapabilities(
	ctx context.Context,
	_ *storage.GetCapabilitiesRequest,
) (*storage.GetCapabilitiesResponse, error) {
	caps, err := h.traceReader.SearchCapabilities(ctx)
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return nil, status.Error(codes.Unimplemented, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &storage.GetCapabilitiesResponse{
		Search: &storage.SearchCapabilities{
			WithoutServiceName:  caps.WithoutServiceName,
			SameSpanConjunction: caps.SameSpanConjunction,
			Filter:              toProtoFilterCapabilities(caps.Filter),
			Paginated:           caps.Paginated,
			SpanSearch:          caps.SpanSearch,
			SpanSorting:         caps.SpanSorting,
		},
	}, nil
}

// toTraceQueryParams translates a wire query into the reader's shape. It also finalizes the
// filter, because the decoder only builds the tree and does not validate it, and it refuses a
// query that carries both a filter and the legacy predicate fields (RFC 0005 §7). Both refusals
// are InvalidArgument. It does not apply the pagination feature gate or consult the reader's
// capabilities: those belong to the query service (ADR-013).
func (*Handler) toTraceQueryParams(t *storage.TraceQueryParameters) (tracestore.TraceQueryParams, error) {
	if t == nil {
		return tracestore.TraceQueryParams{}, status.Error(codes.InvalidArgument, "missing query")
	}
	filter, err := expressionproto.CallFromProto(t.GetFilter())
	if err == nil && filter != nil {
		filter, err = tracestore.FinalizeFilter(filter)
	}
	if err != nil {
		return tracestore.TraceQueryParams{}, status.Error(codes.InvalidArgument, err.Error())
	}
	depth := t.SearchDepth
	if depth < 0 || depth > int32(tracestore.MaxSearchDepth) {
		return tracestore.TraceQueryParams{}, status.Errorf(codes.InvalidArgument, "SearchDepth must be in [0, %d]", tracestore.MaxSearchDepth)
	}
	searchDepth := uint32(depth)
	query := tracestore.TraceQueryParams{
		ServiceName:   t.ServiceName,
		OperationName: t.OperationName,
		Attributes:    convertKeyValueListToMap(t.Attributes),
		StartTimeMin:  t.StartTimeMin,
		StartTimeMax:  t.StartTimeMax,
		DurationMin:   t.DurationMin,
		DurationMax:   t.DurationMax,
		SearchDepth:   searchDepth,
		Filter:        filter,
	}
	if pagination := t.GetPagination(); pagination != nil {
		query.Pagination = &tracestore.Pagination{
			PageSize:  pagination.GetPageSize(),
			PageToken: tracestore.PageToken(pagination.GetPageToken()),
		}
	}
	if err := query.EnsureFilterStandsAlone(); err != nil {
		return tracestore.TraceQueryParams{}, status.Error(codes.InvalidArgument, err.Error())
	}
	return query, nil
}

func convertKeyValueListToMap(kvList []*storage.KeyValue) pcommon.Map {
	m := pcommon.NewMap()
	for _, kv := range kvList {
		if kv == nil || kv.Value == nil {
			continue
		}
		setValueToMap(m, kv.Key, kv.Value)
	}
	return m
}

func setValueToMap(m pcommon.Map, key string, av *storage.AnyValue) {
	switch v := av.Value.(type) {
	case *storage.AnyValue_StringValue:
		m.PutStr(key, v.StringValue)
	case *storage.AnyValue_BoolValue:
		m.PutBool(key, v.BoolValue)
	case *storage.AnyValue_IntValue:
		m.PutInt(key, v.IntValue)
	case *storage.AnyValue_DoubleValue:
		m.PutDouble(key, v.DoubleValue)
	case *storage.AnyValue_BytesValue:
		m.PutEmptyBytes(key).FromRaw(v.BytesValue)
	case *storage.AnyValue_ArrayValue:
		sliceVal := m.PutEmptySlice(key)
		for _, elem := range v.ArrayValue.Values {
			if elem == nil {
				sliceVal.AppendEmpty()
				continue
			}
			setValueToSlice(sliceVal, elem)
		}
	case *storage.AnyValue_KvlistValue:
		mapVal := m.PutEmptyMap(key)
		for _, kv := range v.KvlistValue.Values {
			if kv == nil || kv.Value == nil {
				continue
			}
			setValueToMap(mapVal, kv.Key, kv.Value)
		}
	default:
		return // unreachable
	}
}

func setValueToSlice(slice pcommon.Slice, av *storage.AnyValue) {
	switch v := av.Value.(type) {
	case *storage.AnyValue_StringValue:
		slice.AppendEmpty().SetStr(v.StringValue)
	case *storage.AnyValue_BoolValue:
		slice.AppendEmpty().SetBool(v.BoolValue)
	case *storage.AnyValue_IntValue:
		slice.AppendEmpty().SetInt(v.IntValue)
	case *storage.AnyValue_DoubleValue:
		slice.AppendEmpty().SetDouble(v.DoubleValue)
	case *storage.AnyValue_BytesValue:
		slice.AppendEmpty().SetEmptyBytes().FromRaw(v.BytesValue)
	case *storage.AnyValue_ArrayValue:
		newSlice := slice.AppendEmpty().SetEmptySlice()
		for _, subElem := range v.ArrayValue.Values {
			if subElem == nil {
				newSlice.AppendEmpty()
				continue
			}
			setValueToSlice(newSlice, subElem)
		}
	case *storage.AnyValue_KvlistValue:
		newMap := slice.AppendEmpty().SetEmptyMap()
		for _, kv := range v.KvlistValue.Values {
			if kv == nil || kv.Value == nil {
				continue
			}
			setValueToMap(newMap, kv.Key, kv.Value)
		}
	default:
		return // unreachable
	}
}
