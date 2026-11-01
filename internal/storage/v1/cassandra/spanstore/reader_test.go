// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

type spanReaderTest struct {
	session     *mocks.Session
	logger      *zap.Logger
	logBuffer   *testutils.Buffer
	traceBuffer *tracetest.InMemoryExporter
	reader      *SpanReader
}

func tracerProvider(t *testing.T) (trace.TracerProvider, *tracetest.InMemoryExporter, func()) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSyncer(exporter),
	)
	closer := func() {
		require.NoError(t, tp.Shutdown(context.Background()))
	}
	return tp, exporter, closer
}

func withSpanReader(t *testing.T, fn func(r *spanReaderTest)) {
	session := &mocks.Session{}
	query := &mocks.Query{}
	session.On("Query",
		fmt.Sprintf(tableCheckStmt, schemas[latestVersion].tableName),
		mock.Anything).Return(query)
	query.On("Exec").Return(nil)
	logger, logBuffer := testutils.NewLogger()
	metricsFactory := metricstest.NewFactory(0)
	tracer, exp, closer := tracerProvider(t)
	defer closer()
	reader, err := NewSpanReader(session, metricsFactory, logger, tracer.Tracer("test"))
	require.NoError(t, err)
	r := &spanReaderTest{
		session:     session,
		logger:      logger,
		logBuffer:   logBuffer,
		traceBuffer: exp,
		reader:      reader,
	}
	fn(r)
}

func TestNewSpanReader(t *testing.T) {
	t.Run("test span reader creation", func(t *testing.T) {
		withSpanReader(t, func(r *spanReaderTest) {
			assert.NotNil(t, r.reader)
		})
	})

	t.Run("test span reader creation error", func(t *testing.T) {
		session := &mocks.Session{}
		query := &mocks.Query{}
		session.On("Query",
			fmt.Sprintf(tableCheckStmt, schemas[latestVersion].tableName),
			mock.Anything).Return(query)
		session.On("Query",
			fmt.Sprintf(tableCheckStmt, schemas[previousVersion].tableName),
			mock.Anything).Return(query)
		query.On("Exec").Return(errors.New("table does not exist"))
		logger, _ := testutils.NewLogger()
		metricsFactory := metricstest.NewFactory(0)
		tracer, _, closer := tracerProvider(t)
		defer closer()

		_, err := NewSpanReader(session, metricsFactory, logger, tracer.Tracer("test"))

		require.EqualError(t, err, "neither table operation_names_v2 nor operation_names exist")
	})
}

func TestSpanReaderGetServices(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		r.reader.serviceNamesReader = func() ([]string, error) { return []string{"service-a"}, nil }
		s, err := r.reader.GetServices(context.Background())
		require.NoError(t, err)
		assert.Equal(t, []string{"service-a"}, s)
	})
}

func TestSpanReaderGetOperations(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		expectedOperations := []tracestore.Operation{
			{
				Name:     "operation-a",
				SpanKind: "server",
			},
		}
		r.reader.operationNamesReader = func(_ tracestore.OperationQueryParams) ([]tracestore.Operation, error) {
			return expectedOperations, nil
		}
		s, err := r.reader.GetOperations(context.Background(),
			tracestore.OperationQueryParams{ServiceName: "service-x", SpanKind: "server"})
		require.NoError(t, err)
		assert.Equal(t, expectedOperations, s)
	})
}

func TestSpanReaderGetTrace(t *testing.T) {
	testCases := []struct {
		scanner     any
		closeErr    error
		expectedErr string
	}{
		{scanner: matchOnce()},
		{
			scanner:     matchOnce(),
			closeErr:    errors.New("error on close()"),
			expectedErr: "error reading traces from storage: error on close()",
		},
	}
	for _, tc := range testCases {
		testCase := tc // capture loop var
		t.Run("expected err="+testCase.expectedErr, func(t *testing.T) {
			withSpanReader(t, func(r *spanReaderTest) {
				iter := &mocks.Iterator{}
				iter.On("Scan", testCase.scanner).Return(true)
				iter.On("Scan", mock.Anything).Return(false)
				iter.On("Close").Return(testCase.closeErr)

				query := &mocks.Query{}
				query.On("Consistency", cassandra.One).Return(query)
				query.On("IterContext", mock.Anything).Return(iter)

				r.session.On("Query", mock.AnythingOfType("string"), mock.Anything).Return(query)

				spans, err := r.reader.GetTrace(context.Background(), dbmodel.TraceID{})
				if testCase.expectedErr == "" {
					require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
					require.NoError(t, err)
					assert.NotNil(t, spans)
				} else {
					require.ErrorContains(t, err, testCase.expectedErr)
					assert.Nil(t, spans)
				}
			})
		})
	}
}

func TestSpanReaderGetTrace_TraceNotFound(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		iter := &mocks.Iterator{}
		iter.On("Scan", mock.Anything).Return(false)
		iter.On("Close").Return(nil)

		query := &mocks.Query{}
		query.On("Consistency", cassandra.One).Return(query)
		query.On("IterContext", mock.Anything).Return(iter)

		r.session.On("Query", mock.AnythingOfType("string"), mock.Anything).Return(query)

		spans, err := r.reader.GetTrace(context.Background(), dbmodel.TraceID{})
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		assert.Nil(t, spans)
		require.NoError(t, err)
	})
}

func TestSpanReaderGetTraceCanceledBeforeRead(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		spans, err := r.reader.GetTrace(ctx, dbmodel.TraceID{})
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, spans)
		r.session.AssertNotCalled(t, "Query", querySpanByTraceID, mock.Anything)
	})
}

func TestSpanReaderGetTraceCanceledDuringRead(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		iter := mocks.NewIterator(t)
		iter.On("Scan", mock.Anything).Run(func(mock.Arguments) { cancel() }).Return(true).Once()
		iter.On("Close").Return(nil).Once()
		query := mocks.NewQuery(t)
		query.On("IterContext", mock.MatchedBy(func(got context.Context) bool {
			return got.Done() == ctx.Done()
		})).Return(iter).Once()
		r.session.On("Query", querySpanByTraceID, mock.Anything).Return(query).Once()

		spans, err := r.reader.GetTrace(ctx, dbmodel.TraceID{})
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, spans)
		iter.AssertNumberOfCalls(t, "Scan", 1)
	})
}

func TestSpanReaderFindTraceIDsCancellation(t *testing.T) {
	for _, kind := range []string{"service", "operation", "tag", "duration"} {
		for _, before := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/before=%v", kind, before), func(t *testing.T) {
				withSpanReader(t, func(r *spanReaderTest) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					params := &tracestore.TraceQueryParams{
						ServiceName: "service-a", SearchDepth: 10,
						StartTimeMin: time.Now().Add(-3 * time.Hour), StartTimeMax: time.Now(),
						Attributes: pcommon.NewMap(),
					}
					statement := queryByServiceName
					switch kind {
					case "service":
						// Service-only search uses the default statement.
					case "operation":
						statement = queryByServiceAndOperationName
						params.OperationName = "operation-a"
					case "tag":
						statement = queryByTag
						params.Attributes.PutStr("first", "value")
						params.Attributes.PutStr("second", "value")
					case "duration":
						statement = queryByDuration
						params.DurationMin = time.Millisecond
					default:
						t.Fatalf("unknown search kind %q", kind)
					}
					query := mocks.NewQuery(t)
					if kind != "duration" {
						query.On("PageSize", 0).Return(query).Once()
					}
					r.session.On("Query", statement, mock.Anything).Return(query).Once()
					if before {
						cancel()
					} else {
						iter := mocks.NewIterator(t)
						iter.On("Scan", mock.Anything).Run(func(mock.Arguments) { cancel() }).Return(true).Once()
						iter.On("Close").Return(nil).Once()
						query.On("IterContext", mock.MatchedBy(func(got context.Context) bool {
							return got.Done() == ctx.Done()
						})).Return(iter).Once()
						query.On("String").Return(statement).Once()
					}

					ids, err := r.reader.FindTraceIDs(ctx, params)
					require.ErrorIs(t, err, context.Canceled)
					require.Nil(t, ids)
					r.session.AssertExpectations(t)
				})
			})
		}
	}
}

func TestSpanReaderFindTracesBadRequest(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		for _, err := range r.reader.FindTraces(context.Background(), nil) {
			require.Error(t, err)
		}
		require.Empty(t, r.traceBuffer.GetSpans(), "Spans Not recorded")
	})
}

func TestSpanReaderFindTraces(t *testing.T) {
	testCases := []struct {
		caption                           string
		numTraces                         uint32
		queryTags                         bool
		queryOperation                    bool
		queryDuration                     bool
		emptyTrace                        bool
		mainQueryError                    error
		tagsQueryError                    error
		serviceNameAndOperationQueryError error
		durationQueryError                error
		loadQueryError                    error
		expectedCount                     int
		expectedError                     string
		expectedLogs                      []string
		breakIter                         bool
	}{
		{
			caption:       "main query",
			expectedCount: 2,
		},
		{
			caption:       "tag query",
			expectedCount: 2,
			queryTags:     true,
		},
		{
			caption:       "with limit",
			numTraces:     1,
			expectedCount: 1,
		},
		{
			caption:        "main query error",
			mainQueryError: errors.New("main query error"),
			expectedError:  "main query error",
			expectedLogs: []string{
				"Failed to exec query",
				"main query error",
			},
		},
		{
			caption:        "tags query error",
			queryTags:      true,
			tagsQueryError: errors.New("tags query error"),
			expectedError:  "tags query error",
			expectedLogs: []string{
				"Failed to exec query",
				"tags query error",
			},
		},
		{
			caption:        "operation name query",
			queryOperation: true,
			numTraces:      0,
			expectedCount:  2,
		},
		{
			caption:        "operation name and tag query",
			queryTags:      true,
			queryOperation: true,
			expectedCount:  2,
		},
		{
			caption:                           "operation name and tag error on operation query",
			queryTags:                         true,
			queryOperation:                    true,
			serviceNameAndOperationQueryError: errors.New("operation query error"),
			expectedError:                     "operation query error",
			expectedLogs: []string{
				"Failed to exec query",
				"operation query error",
			},
		},
		{
			caption:        "operation name and tag error on tag query",
			queryTags:      true,
			queryOperation: true,
			tagsQueryError: errors.New("tags query error"),
			expectedError:  "tags query error",
			expectedLogs: []string{
				"Failed to exec query",
				"tags query error",
			},
		},
		{
			caption:       "duration query",
			queryDuration: true,
			numTraces:     1,
			expectedCount: 1,
		},
		{
			caption:            "duration query error",
			queryDuration:      true,
			durationQueryError: errors.New("duration query error"),
			expectedError:      "duration query error",
			expectedLogs: []string{
				"Failed to exec query",
				"duration query error",
			},
		},
		{
			caption:       "empty trace skipped",
			emptyTrace:    true,
			expectedCount: 0,
		},
		{
			caption:        "load trace error",
			loadQueryError: errors.New("load query error"),
			expectedCount:  0,
			expectedLogs: []string{
				"Failure to read trace",
				"error reading traces from storage: load query error",
				`"trace_id":"0000000000000001"`,
				`"trace_id":"0000000000000002"`,
			},
		},
		{
			caption:        "load trace canceled",
			loadQueryError: context.Canceled,
			expectedError:  "error reading traces from storage: context canceled",
		},
		{
			caption:        "load trace deadline exceeded",
			loadQueryError: context.DeadlineExceeded,
			expectedError:  "error reading traces from storage: context deadline exceeded",
		},
		{
			caption:       "break iter",
			expectedCount: 1,
			breakIter:     true,
		},
	}
	for _, tc := range testCases {
		testCase := tc // capture loop var
		t.Run(testCase.caption, func(t *testing.T) {
			withSpanReader(t, func(r *spanReaderTest) {
				// scanMatcher can match Iter.Scan() parameters and set trace ID fields
				scanMatcher := func(_ /* name */ string) any {
					traceIDs := []dbmodel.TraceID{
						{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1},
						{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2},
					}
					scanFunc := func(args []any) bool {
						if len(traceIDs) == 0 {
							return false
						}
						for _, arg := range args {
							if ptr, ok := arg.(*dbmodel.TraceID); ok {
								*ptr = traceIDs[0]
								break
							}
						}
						traceIDs = traceIDs[1:]
						return true
					}
					return mock.MatchedBy(scanFunc)
				}

				mockQuery := func(queryErr error) *mocks.Query {
					iter := &mocks.Iterator{}
					iter.On("Scan", scanMatcher("queryIter")).Return(true)
					iter.On("Scan", mock.Anything).Return(false)
					iter.On("Close").Return(queryErr)

					query := &mocks.Query{}
					query.On("Bind", mock.Anything).Return(query)
					query.On("Consistency", cassandra.One).Return(query)
					query.On("PageSize", 0).Return(query)
					query.On("IterContext", mock.Anything).Return(iter)
					query.On("String").Return("queryString")

					return query
				}

				mainQuery := mockQuery(testCase.mainQueryError)
				tagsQuery := mockQuery(testCase.tagsQueryError)
				operationQuery := mockQuery(testCase.serviceNameAndOperationQueryError)
				durationQuery := mockQuery(testCase.durationQueryError)

				makeLoadQuery := func() *mocks.Query {
					loadQueryIter := &mocks.Iterator{}
					if !testCase.emptyTrace {
						loadQueryIter.On("Scan", scanMatcher("loadIter")).Return(true)
					}
					loadQueryIter.On("Scan", mock.Anything).Return(false)
					loadQueryIter.On("Close").Return(testCase.loadQueryError)

					loadQuery := &mocks.Query{}
					loadQuery.On("Consistency", cassandra.One).Return(loadQuery)
					loadQuery.On("IterContext", mock.Anything).Return(loadQueryIter)
					loadQuery.On("PageSize", mock.Anything).Return(loadQuery)
					return loadQuery
				}

				r.session.On("Query",
					queryByServiceName,
					mock.Anything).Return(mainQuery)
				r.session.On("Query",
					queryByTag,
					mock.Anything).Return(tagsQuery)
				r.session.On("Query",
					queryByServiceAndOperationName,
					mock.Anything).Return(operationQuery)
				r.session.On("Query",
					queryByDuration,
					mock.Anything).Return(durationQuery)
				r.session.On("Query",
					stringMatcher("SELECT trace_id"),
					matchOnce()).Return(makeLoadQuery())
				r.session.On("Query",
					stringMatcher("SELECT trace_id"),
					mock.Anything).Return(makeLoadQuery())

				queryParams := &tracestore.TraceQueryParams{
					ServiceName:  "service-a",
					SearchDepth:  100,
					StartTimeMax: time.Now(),
					StartTimeMin: time.Now().Add(-1 * time.Minute * 30),
					Attributes:   pcommon.NewMap(),
				}

				queryParams.SearchDepth = testCase.numTraces
				if testCase.queryTags {
					queryParams.Attributes.PutStr("x", "y")
				}
				if testCase.queryOperation {
					queryParams.OperationName = "operation-b"
				}
				if testCase.queryDuration {
					queryParams.DurationMin = time.Minute
					queryParams.DurationMax = time.Minute * 3
				}
				var res []dbmodel.Trace
				var err error
				for tr, inerr := range r.reader.FindTraces(context.Background(), queryParams) {
					if inerr != nil {
						err = inerr
						break
					}
					res = append(res, tr)
					if testCase.breakIter {
						break
					}
				}
				if testCase.expectedError == "" {
					require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
					require.NoError(t, err)
					assert.Len(t, res, testCase.expectedCount, "expecting certain number of traces")
				} else {
					require.EqualError(t, err, testCase.expectedError)
				}
				for _, expectedLog := range testCase.expectedLogs {
					assert.Contains(t, r.logBuffer.String(), expectedLog)
				}
				if len(testCase.expectedLogs) == 0 {
					assert.Empty(t, r.logBuffer.String())
				}
			})
		})
	}
}

func TestSpanReaderFindTraceIDsDurationStopsAtSearchDepth(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		// Every hourly bucket query returns one new trace ID: the iterator
		// alternates between yielding a row and ending that query's rows.
		var lastID byte
		var rowSent bool
		scanRow := mock.MatchedBy(func(args []any) bool {
			if rowSent {
				rowSent = false
				return false
			}
			for _, arg := range args {
				if ptr, ok := arg.(*dbmodel.TraceID); ok {
					lastID++
					*ptr = dbmodel.TraceID{15: lastID}
					rowSent = true
					return true
				}
			}
			return false
		})
		iter := &mocks.Iterator{}
		iter.On("Scan", scanRow).Return(true)
		iter.On("Scan", mock.Anything).Return(false)
		iter.On("Close").Return(nil)

		bucketQueries := 0
		query := &mocks.Query{}
		query.On("IterContext", mock.Anything).Run(func(mock.Arguments) { bucketQueries++ }).Return(iter)
		r.session.On("Query", queryByDuration, mock.Anything).Return(query)

		now := time.Now()
		traceIDs, err := r.reader.FindTraceIDs(context.Background(), &tracestore.TraceQueryParams{
			ServiceName:  "service-a",
			StartTimeMin: now.Add(-3 * time.Hour),
			StartTimeMax: now,
			DurationMin:  time.Minute,
			SearchDepth:  1,
			Attributes:   pcommon.NewMap(),
		})
		require.NoError(t, err)

		// The newest bucket already fills the search depth, so no older bucket is queried
		// and the trace returned is the one from the newest bucket.
		assert.Equal(t, 1, bucketQueries)
		assert.Equal(t, []dbmodel.TraceID{{15: 1}}, traceIDs)
	})
}

func TestSpanReaderFindTraceIDsDurationBoundsStartTime(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		iter := &mocks.Iterator{}
		iter.On("Scan", mock.Anything).Return(false)
		iter.On("Close").Return(nil)
		query := &mocks.Query{}
		query.On("IterContext", mock.Anything).Return(iter)

		var bound []any
		r.session.On("Query", queryByDuration, mock.MatchedBy(func(args []any) bool {
			bound = args
			return true
		})).Return(query)

		from := time.Date(2026, 10, 23, 10, 15, 0, 0, time.UTC)
		to := from.Add(5 * time.Minute)
		_, err := r.reader.FindTraceIDs(context.Background(), &tracestore.TraceQueryParams{
			ServiceName:  "service-a",
			StartTimeMin: from,
			StartTimeMax: to,
			DurationMin:  time.Second,
			SearchDepth:  20,
			Attributes:   pcommon.NewMap(),
		})
		require.NoError(t, err)

		// The hourly bucket is wider than the window, so the window must be passed to the query.
		require.GreaterOrEqual(t, len(bound), 8)
		assert.Equal(t, model.TimeAsEpochMicroseconds(from), bound[5])
		assert.Equal(t, model.TimeAsEpochMicroseconds(to), bound[6])
		assert.Contains(t, queryByDuration, "start_time > ? AND start_time < ?")
	})
}

func TestSpanReaderFindTraceIDsDurationWindowGateDisabled(t *testing.T) {
	testutils.SetFeatureGate(t, DurationWindowGate, false)
	withSpanReader(t, func(r *spanReaderTest) {
		iter := &mocks.Iterator{}
		iter.On("Scan", mock.Anything).Return(false)
		iter.On("Close").Return(nil)
		query := &mocks.Query{}
		query.On("IterContext", mock.Anything).Return(iter)

		var bound []any
		r.session.On("Query", queryByDurationLegacy, mock.MatchedBy(func(args []any) bool {
			bound = args
			return true
		})).Return(query)

		from := time.Date(2026, 10, 23, 10, 15, 0, 0, time.UTC)
		_, err := r.reader.FindTraceIDs(context.Background(), &tracestore.TraceQueryParams{
			ServiceName:  "service-a",
			StartTimeMin: from,
			StartTimeMax: from.Add(5 * time.Minute),
			DurationMin:  time.Second,
			SearchDepth:  20,
			Attributes:   pcommon.NewMap(),
		})
		require.NoError(t, err)
		assert.Len(t, bound, 6)
		assert.NotContains(t, queryByDurationLegacy, "ALLOW FILTERING")
	})
}

func TestTraceQueryParameterValidation(t *testing.T) {
	attr := pcommon.NewMap()
	attr.PutStr("michael", "jackson")
	tsp := &tracestore.TraceQueryParams{
		ServiceName: "",
		Attributes:  attr,
	}
	// A service-less query is refused rather than run against an empty partition key, and
	// is marked unsupported so a caller can tell it apart from a malformed query.
	err := validateQuery(tsp)
	require.ErrorIs(t, err, ErrServiceNameNotSet)
	require.ErrorIs(t, err, errors.ErrUnsupported)

	// Attributes are not what makes it invalid: the service name alone is.
	noAttrs := &tracestore.TraceQueryParams{Attributes: pcommon.NewMap()}
	require.ErrorIs(t, validateQuery(noAttrs), errors.ErrUnsupported)

	tsp.ServiceName = "serviceName"
	tsp.StartTimeMin = time.Now()
	tsp.StartTimeMax = time.Now().Add(-1 * time.Hour)
	err = validateQuery(tsp)
	require.EqualError(t, err, ErrStartTimeMinGreaterThanMax.Error())

	tsp.StartTimeMin = time.Now().Add(-12 * time.Hour)
	tsp.DurationMin = time.Hour
	tsp.DurationMax = time.Minute
	err = validateQuery(tsp)
	require.EqualError(t, err, ErrDurationMinGreaterThanMax.Error())

	tsp.DurationMin = time.Minute
	tsp.DurationMax = time.Hour
	err = validateQuery(tsp)
	require.ErrorIs(t, err, ErrDurationAndTagQueryNotSupported)
	require.ErrorIs(t, err, errors.ErrUnsupported)

	tsp.StartTimeMin = time.Time{} // time.Unix(0,0) doesn't work because timezones
	tsp.StartTimeMax = time.Time{}
	err = validateQuery(tsp)
	require.EqualError(t, err, ErrStartAndEndTimeNotSet.Error())
}
