// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	casmetrics "github.com/jaegertracing/jaeger/internal/storage/cassandra/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

// DurationWindowGate makes duration searches honor the requested start-time
// window. The new query needs ALLOW FILTERING, which clusters running with
// allow_filtering_enabled: false reject; disabling the gate restores the old
// query, which ignores the window.
var DurationWindowGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.cassandra.duration.timeWindow",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription(
		"When enabled (the default), Cassandra duration searches only return traces "+
			"that started inside the requested time window. This needs ALLOW FILTERING, "+
			"so clusters that disable it fail duration searches. Disable the gate to "+
			"restore the old query, which ignores the window.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/pull/9932"),
)

const (
	bucketRange        = `(0,1,2,3,4,5,6,7,8,9)`
	querySpanByTraceID = `
		SELECT trace_id, span_id, parent_id, operation_name, flags, start_time, duration, tags, logs, refs, process
		FROM traces
		WHERE trace_id = ?`
	querySpanOperationByTraceID = `
		SELECT operation_name, start_time, process
		FROM traces
		WHERE trace_id = ?`
	queryByTag = `
		SELECT trace_id
		FROM tag_index
		WHERE service_name = ? AND tag_key = ? AND tag_value = ? and start_time > ? and start_time < ?
		ORDER BY start_time DESC
		LIMIT ?`
	queryByServiceName = `
		SELECT trace_id
		FROM service_name_index
		WHERE bucket IN ` + bucketRange + ` AND service_name = ? AND start_time > ? AND start_time < ?
		ORDER BY start_time DESC
		LIMIT ?`
	queryByServiceAndOperationName = `
		SELECT trace_id
		FROM service_operation_index
		WHERE service_name = ? AND operation_name = ? AND start_time > ? AND start_time < ?
		ORDER BY start_time DESC
		LIMIT ?`
	queryByDuration = `
		SELECT trace_id
		FROM duration_index
		WHERE bucket = ? AND service_name = ? AND operation_name = ? AND duration >= ? AND duration <= ?
		AND start_time > ? AND start_time < ?
		LIMIT ?
		ALLOW FILTERING`
	// queryByDurationLegacy ignores the requested time window. It is used when
	// DurationWindowGate is disabled.
	queryByDurationLegacy = `
		SELECT trace_id
		FROM duration_index
		WHERE bucket = ? AND service_name = ? AND operation_name = ? AND duration >= ? AND duration <= ?
		LIMIT ?`

	defaultNumTraces = 100
	// limitMultiple exists because many spans that are returned from indices can have the same trace, limitMultiple increases
	// the number of responses from the index, so we can respect the user's limit value they provided.
	limitMultiple = 3
)

var (
	// ErrServiceNameNotSet occurs when attempting to query with an empty service name
	ErrServiceNameNotSet = errors.New("service Name must be set")

	// ErrStartTimeMinGreaterThanMax occurs when start time min is above start time max
	ErrStartTimeMinGreaterThanMax = errors.New("start Time Minimum is above Maximum")

	// ErrDurationMinGreaterThanMax occurs when duration min is above duration max
	ErrDurationMinGreaterThanMax = errors.New("duration Minimum is above Maximum")

	// ErrMalformedRequestObject occurs when a request object is nil
	ErrMalformedRequestObject = errors.New("malformed request object")

	// ErrDurationAndTagQueryNotSupported occurs when duration and tags are both set. It matches
	// errors.ErrUnsupported, because the same query is valid on a backend that can intersect the
	// two indices.
	ErrDurationAndTagQueryNotSupported = tracestore.Unsupported("cannot query for duration and tags simultaneously")

	// ErrStartAndEndTimeNotSet occurs when start time and end time are not set
	ErrStartAndEndTimeNotSet = errors.New("start and End Time must be set")
)

type serviceNamesReader func() ([]string, error)

type operationNamesReader func(query tracestore.OperationQueryParams) ([]tracestore.Operation, error)

type spanReaderMetrics struct {
	readTraces                 *casmetrics.Table
	queryTrace                 *casmetrics.Table
	queryTagIndex              *casmetrics.Table
	queryDurationIndex         *casmetrics.Table
	queryServiceOperationIndex *casmetrics.Table
	queryServiceNameIndex      *casmetrics.Table
}

// CoreSpanReader is the primary Cassandra span reader that returns raw database
// model types (dbmodel.*) without any conversion to external API types. It serves
// as the foundation for the v2 tracestore.TraceReader, which wraps CoreSpanReader
// and converts dbmodel types directly to OTLP (ptrace.*) via FromDBModel.
//
// This mirrors the pattern used by the Elasticsearch storage backend.
type CoreSpanReader interface {
	GetServices(ctx context.Context) ([]string, error)
	GetOperations(ctx context.Context, query tracestore.OperationQueryParams) ([]tracestore.Operation, error)
	GetTrace(ctx context.Context, traceID dbmodel.TraceID) ([]dbmodel.Span, error)
	FindTraceIDs(ctx context.Context, traceQuery *tracestore.TraceQueryParams) ([]dbmodel.TraceID, error)
}

// SpanReader can query for and load traces from Cassandra.
type SpanReader struct {
	session              cassandra.Session
	serviceNamesReader   serviceNamesReader
	operationNamesReader operationNamesReader
	metrics              spanReaderMetrics
	logger               *zap.Logger
	tracer               trace.Tracer
}

// NewSpanReader returns a new SpanReader.
func NewSpanReader(
	session cassandra.Session,
	metricsFactory metrics.Factory,
	logger *zap.Logger,
	tracer trace.Tracer,
) (*SpanReader, error) {
	readFactory := metricsFactory.Namespace(metrics.NSOptions{Name: "read", Tags: nil})
	serviceNamesStorage := NewServiceNamesStorage(session, 0, metricsFactory, logger)
	operationNamesStorage, err := NewOperationNamesStorage(session, 0, metricsFactory, logger)
	if err != nil {
		return nil, err
	}
	return &SpanReader{
		session:              session,
		serviceNamesReader:   serviceNamesStorage.GetServices,
		operationNamesReader: operationNamesStorage.GetOperations,
		metrics: spanReaderMetrics{
			readTraces:                 casmetrics.NewTable(readFactory, "read_traces"),
			queryTrace:                 casmetrics.NewTable(readFactory, "query_traces"),
			queryTagIndex:              casmetrics.NewTable(readFactory, "tag_index"),
			queryDurationIndex:         casmetrics.NewTable(readFactory, "duration_index"),
			queryServiceOperationIndex: casmetrics.NewTable(readFactory, "service_operation_index"),
			queryServiceNameIndex:      casmetrics.NewTable(readFactory, "service_name_index"),
		},
		logger: logger,
		tracer: tracer,
	}, nil
}

// GetServices returns all services traced by Jaeger
func (s *SpanReader) GetServices(context.Context) ([]string, error) {
	return s.serviceNamesReader()
}

// GetOperations returns all operations for a specific service traced by Jaeger
func (s *SpanReader) GetOperations(
	_ context.Context,
	query tracestore.OperationQueryParams,
) ([]tracestore.Operation, error) {
	return s.operationNamesReader(query)
}

func (s *SpanReader) readTrace(ctx context.Context, traceID dbmodel.TraceID) ([]dbmodel.Span, error) {
	ctx, span := s.startSpanForQuery(ctx, "readTrace", querySpanByTraceID)
	defer span.End()
	span.SetAttributes(attribute.Key("trace_id").String(traceID.String()))

	spans, err := s.readTraceInSpan(ctx, traceID)
	logErrorToSpan(span, err)
	return spans, err
}

func (s *SpanReader) readTraceInSpan(_ context.Context, traceID dbmodel.TraceID) ([]dbmodel.Span, error) {
	start := time.Now()
	q := s.session.Query(querySpanByTraceID, traceID)
	i := q.Iter()
	var traceIDFromSpan dbmodel.TraceID
	var startTime, spanID, duration, parentID int64
	var flags int32
	var operationName string
	var dbProcess dbmodel.Process
	var refs []dbmodel.SpanRef
	var tags []dbmodel.KeyValue
	var logs []dbmodel.Log
	var spans []dbmodel.Span
	for i.Scan(&traceIDFromSpan, &spanID, &parentID, &operationName, &flags, &startTime, &duration, &tags, &logs, &refs, &dbProcess) {
		spans = append(spans, dbmodel.Span{
			TraceID:       traceIDFromSpan,
			SpanID:        spanID,
			ParentID:      parentID,
			OperationName: operationName,
			Flags:         flags,
			StartTime:     startTime,
			Duration:      duration,
			Tags:          tags,
			Logs:          logs,
			Refs:          refs,
			Process:       dbProcess,
			ServiceName:   dbProcess.ServiceName,
		})
	}

	err := i.Close()
	s.metrics.readTraces.Emit(err, time.Since(start))
	if err != nil {
		return nil, fmt.Errorf("error reading traces from storage: %w", err)
	}
	return spans, nil
}

// GetTrace takes a traceID and returns the spans associated with that traceID
func (s *SpanReader) GetTrace(ctx context.Context, traceID dbmodel.TraceID) ([]dbmodel.Span, error) {
	return s.readTrace(ctx, traceID)
}

func validateQuery(p *tracestore.TraceQueryParams) error {
	if p == nil {
		return ErrMalformedRequestObject
	}
	// Every index is keyed by service name, so a query without one has no partition to
	// read: queryByService would run with an empty partition key and return zero rows,
	// which is indistinguishable from "no matching traces". Refusing it says what is
	// actually true (RFC 0013 §3.3); the query service normally rejects such a query
	// first, from the capability this reader declares.
	if p.ServiceName == "" {
		return fmt.Errorf("%w: %w", ErrServiceNameNotSet, errors.ErrUnsupported)
	}
	if p.StartTimeMin.IsZero() || p.StartTimeMax.IsZero() {
		return ErrStartAndEndTimeNotSet
	}
	if !p.StartTimeMin.IsZero() && !p.StartTimeMax.IsZero() && p.StartTimeMax.Before(p.StartTimeMin) {
		return ErrStartTimeMinGreaterThanMax
	}
	if p.DurationMin != 0 && p.DurationMax != 0 && p.DurationMin > p.DurationMax {
		return ErrDurationMinGreaterThanMax
	}
	if (p.DurationMin != 0 || p.DurationMax != 0) && p.Attributes.Len() > 0 {
		return ErrDurationAndTagQueryNotSupported
	}
	return nil
}

// FindTraceIDs retrieve traceIDs that match the traceQuery
func (s *SpanReader) FindTraceIDs(ctx context.Context, traceQuery *tracestore.TraceQueryParams) ([]dbmodel.TraceID, error) {
	if err := validateQuery(traceQuery); err != nil {
		return nil, err
	}
	if traceQuery.SearchDepth == 0 {
		traceQuery.SearchDepth = defaultNumTraces
	}

	dbTraceIDs, err := s.findTraceIDsFromQuery(ctx, traceQuery)
	if err != nil {
		return nil, err
	}

	var traceIDs []dbmodel.TraceID
	for t := range dbTraceIDs {
		if uint64(len(traceIDs)) >= uint64(traceQuery.SearchDepth) {
			break
		}
		traceIDs = append(traceIDs, t)
	}
	return traceIDs, nil
}

func (s *SpanReader) findTraceIDsFromQuery(ctx context.Context, traceQuery *tracestore.TraceQueryParams) (dbmodel.UniqueTraceIDs, error) {
	// See docs/adr/001-cassandra-find-traces-duration.md for rationale: duration queries use the duration_index
	// and are handled as a separate path. validateQuery has already refused a query that also has tags.
	if traceQuery.DurationMin != 0 || traceQuery.DurationMax != 0 {
		return s.queryByDuration(ctx, traceQuery)
	}

	if traceQuery.OperationName != "" {
		traceIds, scanned, err := s.queryByServiceNameAndOperation(ctx, traceQuery)
		if err != nil {
			return nil, err
		}
		if traceQuery.Attributes.Len() > 0 {
			tagTraceIds, err := s.queryByTagsAndLogs(ctx, traceQuery)
			if err != nil {
				return nil, err
			}
			matches := dbmodel.IntersectTraceIDs([]dbmodel.UniqueTraceIDs{
				traceIds,
				tagTraceIds,
			})
			if scanned < uint64(traceQuery.SearchDepth*limitMultiple) {
				return matches, nil
			}
			// The operation index is capped independently of the tag index. Verify
			// tag candidates the capped operation scan may have missed.
			for id := range tagTraceIds {
				if uint64(len(matches)) >= uint64(traceQuery.SearchDepth) {
					break
				}
				if _, found := matches[id]; found {
					continue
				}
				matchesOperation, err := s.traceMatchesOperation(ctx, id, traceQuery)
				if err != nil {
					return nil, err
				}
				if matchesOperation {
					matches.Add(id)
				}
			}
			return matches, nil
		}
		return traceIds, nil
	}
	if traceQuery.Attributes.Len() > 0 {
		return s.queryByTagsAndLogs(ctx, traceQuery)
	}
	return s.queryByService(ctx, traceQuery)
}

func (s *SpanReader) traceMatchesOperation(ctx context.Context, id dbmodel.TraceID, tq *tracestore.TraceQueryParams) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	start := tq.StartTimeMin.UnixMicro()
	end := tq.StartTimeMax.UnixMicro()
	iter := s.session.Query(querySpanOperationByTraceID, id).Iter()
	var operation string
	var timestamp int64
	var process dbmodel.Process
	matched := false
	for ctx.Err() == nil && iter.Scan(&operation, &timestamp, &process) {
		if operation == tq.OperationName && process.ServiceName == tq.ServiceName &&
			timestamp > start && timestamp < end {
			matched = true
			break
		}
	}
	if err := iter.Close(); err != nil {
		return false, fmt.Errorf("error verifying trace operation: %w", err)
	}
	return matched, ctx.Err()
}

func (s *SpanReader) queryByTagsAndLogs(ctx context.Context, tq *tracestore.TraceQueryParams) (dbmodel.UniqueTraceIDs, error) {
	ctx, span := s.startSpanForQuery(ctx, "queryByTagsAndLogs", queryByTag)
	defer span.End()

	results := make([]dbmodel.UniqueTraceIDs, 0, tq.Attributes.Len())
	for k, v := range tq.Attributes.All() {
		_, childSpan := s.tracer.Start(ctx, "queryByTag")
		childSpan.SetAttributes(
			attribute.Key("tag.key").String(k),
			attribute.Key("tag.value").String(v.AsString()),
		)
		query := s.session.Query(
			queryByTag,
			tq.ServiceName,
			k,
			v.AsString(),
			model.TimeAsEpochMicroseconds(tq.StartTimeMin),
			model.TimeAsEpochMicroseconds(tq.StartTimeMax),
			tq.SearchDepth*limitMultiple,
		).PageSize(0)
		t, err := s.executeQuery(childSpan, query, s.metrics.queryTagIndex)
		childSpan.End()
		if err != nil {
			return nil, err
		}
		results = append(results, t)
	}
	return dbmodel.IntersectTraceIDs(results), nil
}

func (s *SpanReader) queryByDuration(ctx context.Context, traceQuery *tracestore.TraceQueryParams) (dbmodel.UniqueTraceIDs, error) {
	ctx, span := s.startSpanForQuery(ctx, "queryByDuration", queryByDuration)
	defer span.End()

	results := dbmodel.UniqueTraceIDs{}

	minDurationMicros := traceQuery.DurationMin.Nanoseconds() / int64(time.Microsecond/time.Nanosecond)
	maxDurationMicros := (time.Hour * 24).Nanoseconds() / int64(time.Microsecond/time.Nanosecond)
	if traceQuery.DurationMax != 0 {
		maxDurationMicros = traceQuery.DurationMax.Nanoseconds() / int64(time.Microsecond/time.Nanosecond)
	}

	// See writer.go:indexByDuration  for how this is indexed
	// This is indexed in hours since epoch
	startTimeByHour := traceQuery.StartTimeMin.Round(durationBucketSize)
	endTimeByHour := traceQuery.StartTimeMax.Round(durationBucketSize)

	for timeBucket := endTimeByHour; timeBucket.After(startTimeByHour) || timeBucket.Equal(startTimeByHour); timeBucket = timeBucket.Add(-1 * durationBucketSize) {
		_, childSpan := s.tracer.Start(ctx, "queryForTimeBucket")
		childSpan.SetAttributes(attribute.Key("timeBucket").String(timeBucket.String()))
		var query cassandra.Query
		if DurationWindowGate.IsEnabled() {
			query = s.session.Query(
				queryByDuration,
				timeBucket,
				traceQuery.ServiceName,
				traceQuery.OperationName,
				minDurationMicros,
				maxDurationMicros,
				model.TimeAsEpochMicroseconds(traceQuery.StartTimeMin),
				model.TimeAsEpochMicroseconds(traceQuery.StartTimeMax),
				traceQuery.SearchDepth*limitMultiple,
			)
		} else {
			query = s.session.Query(
				queryByDurationLegacy,
				timeBucket,
				traceQuery.ServiceName,
				traceQuery.OperationName,
				minDurationMicros,
				maxDurationMicros,
				traceQuery.SearchDepth*limitMultiple,
			)
		}
		t, err := s.executeQuery(childSpan, query, s.metrics.queryDurationIndex)
		childSpan.End()
		if err != nil {
			return nil, err
		}

		// Buckets are walked from the newest, so once the search depth is
		// filled the older buckets cannot add anything that would be returned.
		for traceID := range t {
			results.Add(traceID)
			if uint64(len(results)) == uint64(traceQuery.SearchDepth) {
				return results, nil
			}
		}
	}
	return results, nil
}

func (s *SpanReader) queryByServiceNameAndOperation(ctx context.Context, tq *tracestore.TraceQueryParams) (dbmodel.UniqueTraceIDs, uint64, error) {
	_, span := s.startSpanForQuery(ctx, "queryByServiceNameAndOperation", queryByServiceAndOperationName)
	defer span.End()
	query := s.session.Query(
		queryByServiceAndOperationName,
		tq.ServiceName,
		tq.OperationName,
		model.TimeAsEpochMicroseconds(tq.StartTimeMin),
		model.TimeAsEpochMicroseconds(tq.StartTimeMax),
		tq.SearchDepth*limitMultiple,
	).PageSize(0)
	return s.executeQueryWithRowCount(span, query, s.metrics.queryServiceOperationIndex)
}

func (s *SpanReader) queryByService(ctx context.Context, tq *tracestore.TraceQueryParams) (dbmodel.UniqueTraceIDs, error) {
	_, span := s.startSpanForQuery(ctx, "queryByService", queryByServiceAndOperationName)
	defer span.End()
	query := s.session.Query(
		queryByServiceName,
		tq.ServiceName,
		model.TimeAsEpochMicroseconds(tq.StartTimeMin),
		model.TimeAsEpochMicroseconds(tq.StartTimeMax),
		tq.SearchDepth*limitMultiple,
	).PageSize(0)
	return s.executeQuery(span, query, s.metrics.queryServiceNameIndex)
}

func (s *SpanReader) executeQuery(span trace.Span, query cassandra.Query, tableMetrics *casmetrics.Table) (dbmodel.UniqueTraceIDs, error) {
	ids, _, err := s.executeQueryWithRowCount(span, query, tableMetrics)
	return ids, err
}

func (s *SpanReader) executeQueryWithRowCount(span trace.Span, query cassandra.Query, tableMetrics *casmetrics.Table) (dbmodel.UniqueTraceIDs, uint64, error) {
	start := time.Now()
	i := query.Iter()
	retMe := dbmodel.UniqueTraceIDs{}
	var traceID dbmodel.TraceID
	var rows uint64
	for i.Scan(&traceID) {
		rows++
		retMe.Add(traceID)
	}
	err := i.Close()
	tableMetrics.Emit(err, time.Since(start))
	if err != nil {
		logErrorToSpan(span, err)
		s.logger.Error("Failed to exec query", zap.Error(err), zap.String("query", query.String()))
		return nil, 0, err
	}
	return retMe, rows, nil
}

func (s *SpanReader) startSpanForQuery(ctx context.Context, name, query string) (context.Context, trace.Span) {
	ctx, span := s.tracer.Start(ctx, name)
	span.SetAttributes(
		attribute.Key(otelsemconv.DBQueryTextKey).String(query),
		attribute.Key(otelsemconv.DBSystemKey).String("cassandra"),
		attribute.Key("component").String("gocql"),
	)
	return ctx, span
}

func logErrorToSpan(span trace.Span, err error) {
	if err == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}
