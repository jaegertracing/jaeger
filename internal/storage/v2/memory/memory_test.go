// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/servicehops"
	"github.com/jaegertracing/jaeger/internal/servicehops/fixtures"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	conventions "github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/tenancy"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestNewStore_DefaultConfig(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	td := loadInputTraces(t, 1)
	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)
	traceID1 := fromString(t, "00000000000000010000000000000000")
	traceID2 := fromString(t, "00000000000000020000000000000000")
	getTracesIter := store.GetTraces(context.Background(), tracestore.GetTraceParams{TraceID: traceID1}, tracestore.GetTraceParams{TraceID: traceID2})
	var traces []ptrace.Traces
	for gottd, err := range getTracesIter {
		require.NoError(t, err)
		assert.Len(t, gottd, 1)
		traces = append(traces, gottd[0])
	}
	expected := loadOutputTraces(t, 1)
	testTraces(t, expected, traces[0])
	expected2 := loadOutputTraces(t, 2)
	testTraces(t, expected2, traces[1])
	operations, err := store.GetOperations(context.Background(), tracestore.OperationQueryParams{ServiceName: "service-x"})
	require.NoError(t, err)
	expectedOperations := []tracestore.Operation{
		{
			Name:     "test-general-conversion-2",
			SpanKind: "server",
		},
		{
			Name:     "test-general-conversion-3",
			SpanKind: "client",
		},
		{
			Name:     "test-general-conversion-4",
			SpanKind: "producer",
		},
		{
			Name:     "test-general-conversion-5",
			SpanKind: "consumer",
		},
	}
	slices.SortFunc(operations, func(a, b tracestore.Operation) int {
		return cmp.Compare(a.Name, b.Name)
	})
	assert.Equal(t, expectedOperations, operations)
	expectedServices := []string{"service-x"}
	services, err := store.GetServices(context.Background())
	require.NoError(t, err)
	assert.Equal(t, expectedServices, services)
	queryAttrs := getQueryAttributes()
	findTracesParams := tracestore.TraceQueryParams{
		ServiceName:   "service-x",
		OperationName: "test-general-conversion-2",
		Attributes:    queryAttrs,
		SearchDepth:   5,
	}
	idsIter := store.FindTraceIDs(context.Background(), findTracesParams)
	i := 0
	for chunk, err := range idsIter {
		i++
		require.NoError(t, err)
		assert.Empty(t, chunk.NextPageToken)
		assert.Len(t, chunk.Results, 1)
		assert.Equal(t, traceID1, chunk.Results[0].TraceID)
	}
	assert.Equal(t, 1, i)
	gotIter := store.FindTraces(context.Background(), findTracesParams)
	i = 0
	for foundTraces, err := range gotIter {
		i++
		require.NoError(t, err)
		assert.Len(t, foundTraces, 1)
		testTraces(t, expected, foundTraces[0])
	}
	assert.Equal(t, 1, i)
}

func TestNewStoreTenancy(t *testing.T) {
	tests := []struct {
		name    string
		options tenancy.Options
		wantErr string
	}{
		{name: "disabled"},
		{name: "enabled without tenants", options: tenancy.Options{Enabled: true}, wantErr: "multi-tenancy is enabled with an empty tenant list"},
		{name: "enabled with tenants", options: tenancy.Options{Enabled: true, Tenants: []string{"team-a"}}},
		{
			name:    "enabled with an empty name in the tenant list",
			options: tenancy.Options{Enabled: true, Tenants: []string{"team-a", ""}},
			wantErr: "multi_tenancy.tenants holds an empty tenant name; " +
				"the memory store accepts no call without a tenant when multi-tenancy is enabled; " +
				"remove the empty entry",
		},
		{name: "not enabled with an empty name in the tenant list", options: tenancy.Options{Tenants: []string{""}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, err := NewStore(Configuration{MaxTraces: 10}, tt.options)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, store)
				return
			}
			require.NoError(t, err)
			require.Empty(t, store.perTenant)
		})
	}
}

func TestStoreRejectsUnlistedTenantsWithoutAllocatingRings(t *testing.T) {
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{Enabled: true, Tenants: []string{"allowed"}})
	require.NoError(t, err)

	newTrace := func() ptrace.Traces {
		td := ptrace.NewTraces()
		rs := td.ResourceSpans().AppendEmpty()
		rs.Resource().Attributes().PutStr(conventions.ServiceNameKey, "service-x")
		span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.SetTraceID(fromString(t, "00000000000000010000000000000000"))
		span.SetSpanID(spanIdFromString(t, "0000000000000001"))
		span.SetName("op")
		now := time.Now()
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(now))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(now.Add(time.Second)))
		return td
	}
	firstErr := func(seq func(func(any, error) bool)) error {
		var got error
		seq(func(_ any, err error) bool {
			got = err
			return false
		})
		return got
	}
	traceQuery := tracestore.TraceQueryParams{ServiceName: "service-x", SearchDepth: 10, Attributes: pcommon.NewMap()}

	rejectedCalls := []struct {
		name          string
		ctx           context.Context
		expectedError error
	}{
		{
			name:          "outside-a",
			ctx:           tenancy.WithTenant(context.Background(), "outside-a"),
			expectedError: errUnknownTenant,
		},
		{
			name:          "outside-b",
			ctx:           tenancy.WithTenant(context.Background(), "outside-b"),
			expectedError: errUnknownTenant,
		},
		{
			name:          "no tenant",
			ctx:           context.Background(),
			expectedError: errTenantRequired,
		},
	}
	for _, test := range rejectedCalls {
		t.Run(test.name, func(t *testing.T) {
			ctx := test.ctx

			require.ErrorIs(t, store.WriteTraces(ctx, newTrace()), test.expectedError)
			_, err := store.GetServices(ctx)
			require.ErrorIs(t, err, test.expectedError)
			_, err = store.GetOperations(ctx, tracestore.OperationQueryParams{ServiceName: "service-x"})
			require.ErrorIs(t, err, test.expectedError)
			_, err = store.GetDependencies(ctx, depstore.QueryParameters{})
			require.ErrorIs(t, err, test.expectedError)
			require.ErrorIs(t, firstErr(func(yield func(any, error) bool) {
				for v, err := range store.FindTraces(ctx, traceQuery) {
					if !yield(v, err) {
						return
					}
				}
			}), test.expectedError)
			require.ErrorIs(t, firstErr(func(yield func(any, error) bool) {
				for v, err := range store.FindTraceIDs(ctx, traceQuery) {
					if !yield(v, err) {
						return
					}
				}
			}), test.expectedError)
			require.ErrorIs(t, firstErr(func(yield func(any, error) bool) {
				for v, err := range store.FindSpans(ctx, tracestore.SpanQueryParams{}) {
					if !yield(v, err) {
						return
					}
				}
			}), test.expectedError)
			require.ErrorIs(t, firstErr(func(yield func(any, error) bool) {
				for v, err := range store.GetTraces(ctx, tracestore.GetTraceParams{TraceID: fromString(t, "00000000000000010000000000000000")}) {
					if !yield(v, err) {
						return
					}
				}
			}), test.expectedError)

			require.Empty(t, store.perTenant, "a rejected tenant must not allocate a ring")
		})
	}

	t.Run("listed tenant gets exactly one ring", func(t *testing.T) {
		ctx := tenancy.WithTenant(context.Background(), "allowed")
		require.NoError(t, store.WriteTraces(ctx, newTrace()))
		var found []ptrace.Traces
		for traces, err := range store.FindTraces(ctx, traceQuery) {
			require.NoError(t, err)
			found = append(found, traces...)
		}
		require.Len(t, found, 1)
		require.Len(t, store.perTenant, 1)
		require.Contains(t, store.perTenant, "allowed")
	})

	t.Run("the error for a call without a tenant names what the store accepts", func(t *testing.T) {
		_, err := store.GetServices(context.Background())
		require.EqualError(t, err,
			"no tenant in the call, but multi_tenancy is enabled; "+
				"the store accepts only the tenants of multi_tenancy.tenants")
	})
}

func TestStorePurgeDropsTheRingsOfAllTenants(t *testing.T) {
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{Enabled: true, Tenants: []string{"a", "b"}})
	require.NoError(t, err)
	for _, tenant := range []string{"a", "b"} {
		_, err := store.GetServices(tenancy.WithTenant(context.Background(), tenant))
		require.NoError(t, err)
	}
	require.Len(t, store.perTenant, 2)

	require.NoError(t, store.Purge())

	require.Empty(t, store.perTenant)
}

func TestStoreWithoutTenancyAcceptsOnlyEmptyTenant(t *testing.T) {
	// The Tenants list without Enabled is not a tenant list.
	for _, options := range []tenancy.Options{{}, {Tenants: []string{"acme"}}} {
		store, err := NewStore(Configuration{MaxTraces: 10}, options)
		require.NoError(t, err)

		_, err = store.GetServices(tenancy.WithTenant(context.Background(), "acme"))
		require.ErrorIs(t, err, errTenancyNotEnabled)
		require.EqualError(t, err,
			`tenant "acme" received, but multi_tenancy is not enabled in jaeger_storage; `+
				"move the multi_tenancy block there")
		require.Empty(t, store.perTenant, "a tenant must not allocate a ring when multi_tenancy is not enabled")

		_, err = store.GetServices(context.Background())
		require.NoError(t, err)
		require.Len(t, store.perTenant, 1)
		require.Contains(t, store.perTenant, "")
	}
}

func getQueryAttributes() pcommon.Map {
	queryAttrs := pcommon.NewMap()
	queryAttrs.PutStr("peer.service", "service-y")
	queryAttrs.PutDouble("temperature", 72.5)
	queryAttrs.PutBool(errorAttribute, true)
	queryAttrs.PutStr("event-x", "event-y")
	queryAttrs.PutStr("scope.attributes.2", "attribute-y")
	return queryAttrs
}

func TestFindTraces_WrongQuery(t *testing.T) {
	wrongStringValue := "wrongStringValue"
	startTime := time.Unix(0, int64(1485467191639875000))
	endTime := time.Unix(0, int64(1485467191639880000))
	duration := endTime.Sub(startTime)
	tests := []struct {
		name           string
		modifyQueryFxn func(query *tracestore.TraceQueryParams)
	}{
		{
			name: "wrong service-name",
			modifyQueryFxn: func(query *tracestore.TraceQueryParams) {
				query.ServiceName = wrongStringValue
			},
		},
		{
			name: "wrong tag",
			modifyQueryFxn: func(query *tracestore.TraceQueryParams) {
				attrs := pcommon.NewMap()
				attrs.PutStr(wrongStringValue, wrongStringValue)
				attrs.MoveTo(query.Attributes)
			},
		},
		{
			name: "wrong operation name",
			modifyQueryFxn: func(query *tracestore.TraceQueryParams) {
				query.OperationName = wrongStringValue
			},
		},
		{
			name: "wrong status code",
			modifyQueryFxn: func(query *tracestore.TraceQueryParams) {
				query.Attributes.PutStr(errorAttribute, wrongStringValue)
			},
		},
		{
			name: "wrong min start time",
			modifyQueryFxn: func(query *tracestore.TraceQueryParams) {
				query.StartTimeMin = startTime.Add(1 * time.Hour)
			},
		},
		{
			name: "wrong max start time",
			modifyQueryFxn: func(query *tracestore.TraceQueryParams) {
				query.StartTimeMax = startTime.Add(-1 * time.Hour)
			},
		},
		{
			name: "wrong min duration",
			modifyQueryFxn: func(query *tracestore.TraceQueryParams) {
				query.DurationMin = duration + 1*time.Hour
			},
		},
		{
			name: "wrong max duration",
			modifyQueryFxn: func(query *tracestore.TraceQueryParams) {
				query.DurationMax = duration - 1*time.Hour
			},
		},
	}
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	td := loadInputTraces(t, 1)
	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query := tracestore.TraceQueryParams{
				ServiceName:   "service-x",
				OperationName: "test-general-conversion-2",
				Attributes:    getQueryAttributes(),
				SearchDepth:   10,
			}
			tt.modifyQueryFxn(&query)
			gotIter := store.FindTraces(context.Background(), query)
			iterLength := 0
			for _, err := range gotIter {
				require.NoError(t, err)
				iterLength++
			}
			assert.Equal(t, 0, iterLength)
		})
	}
}

func TestFindTraces_ErrorAttributeStringCompatibility(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)

	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	spans := rs.ScopeSpans().AppendEmpty().Spans()
	traceIDOK := fromString(t, "00000000000000010000000000000000")
	traceIDError := fromString(t, "00000000000000020000000000000000")

	spanOK := spans.AppendEmpty()
	spanOK.SetTraceID(traceIDOK)
	spanOK.Status().SetCode(ptrace.StatusCodeOk)

	spanError := spans.AppendEmpty()
	spanError.SetTraceID(traceIDError)
	spanError.Status().SetCode(ptrace.StatusCodeError)

	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)

	tests := []struct {
		name            string
		queryValue      string
		expectedTraceID pcommon.TraceID
	}{
		{
			name:            "error=true",
			queryValue:      "true",
			expectedTraceID: traceIDError,
		},
		{
			name:            "error=false",
			queryValue:      "false",
			expectedTraceID: traceIDOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			queryAttributes := pcommon.NewMap()
			queryAttributes.PutStr(errorAttribute, tt.queryValue)
			iter := store.FindTraces(context.Background(), tracestore.TraceQueryParams{
				Attributes:  queryAttributes,
				SearchDepth: 10,
			})

			iterLength := 0
			for traces, err := range iter {
				require.NoError(t, err)
				iterLength++
				assert.Len(t, traces, 1)
				assert.Equal(t, tt.expectedTraceID, traces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID())
			}
			assert.Equal(t, 1, iterLength)
		})
	}
}

// TestFindTraces_ErrorFalseMatchesUnsetStatus verifies that error=false matches
// spans with the default (Unset) OTEL status, not only spans explicitly set to
// Ok. Unset is the common case, so excluding it would make error=false drop most
// non-error traces. error=false is the complement of error=true: it must exclude
// only Error spans.
func TestFindTraces_ErrorFalseMatchesUnsetStatus(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)

	td := ptrace.NewTraces()
	spans := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	traceIDUnset := fromString(t, "00000000000000010000000000000000")
	traceIDError := fromString(t, "00000000000000020000000000000000")

	spanUnset := spans.AppendEmpty()
	spanUnset.SetTraceID(traceIDUnset)
	spanUnset.Status().SetCode(ptrace.StatusCodeUnset)

	spanError := spans.AppendEmpty()
	spanError.SetTraceID(traceIDError)
	spanError.Status().SetCode(ptrace.StatusCodeError)

	require.NoError(t, store.WriteTraces(context.Background(), td))

	queryAttributes := pcommon.NewMap()
	queryAttributes.PutBool(errorAttribute, false)
	iter := store.FindTraces(context.Background(), tracestore.TraceQueryParams{
		Attributes:  queryAttributes,
		SearchDepth: 10,
	})

	var gotTraceIDs []pcommon.TraceID
	for traces, err := range iter {
		require.NoError(t, err)
		require.Len(t, traces, 1)
		gotTraceIDs = append(gotTraceIDs, traces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID())
	}

	// error=false returns the Unset-status trace and excludes the Error one.
	assert.Equal(t, []pcommon.TraceID{traceIDUnset}, gotTraceIDs)
}

func TestFindTraces_ErrorAttributeInvalidType(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)

	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	spans := rs.ScopeSpans().AppendEmpty().Spans()

	spanOK := spans.AppendEmpty()
	spanOK.SetTraceID(fromString(t, "00000000000000010000000000000000"))
	spanOK.Status().SetCode(ptrace.StatusCodeOk)

	spanError := spans.AppendEmpty()
	spanError.SetTraceID(fromString(t, "00000000000000020000000000000000"))
	spanError.Status().SetCode(ptrace.StatusCodeError)

	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)

	queryAttributes := pcommon.NewMap()
	queryAttributes.PutInt(errorAttribute, 1)
	iter := store.FindTraces(context.Background(), tracestore.TraceQueryParams{
		Attributes:  queryAttributes,
		SearchDepth: 10,
	})

	iterLength := 0
	for _, err := range iter {
		require.NoError(t, err)
		iterLength++
	}
	assert.Equal(t, 0, iterLength)
}

func TestFindTracesAttributesMatching(t *testing.T) {
	stringVal := "val"
	tests := []struct {
		name       string
		attributes func(td ptrace.Traces) pcommon.Map
	}{
		{
			name: "resource-attributes",
			attributes: func(td ptrace.Traces) pcommon.Map {
				return td.ResourceSpans().At(0).Resource().Attributes()
			},
		},
		{
			name: "scope-attributes",
			attributes: func(td ptrace.Traces) pcommon.Map {
				return td.ResourceSpans().At(0).ScopeSpans().At(0).Scope().Attributes()
			},
		},
		{
			name: "span-attributes",
			attributes: func(td ptrace.Traces) pcommon.Map {
				return td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Attributes()
			},
		},
		{
			name: "event-attributes",
			attributes: func(td ptrace.Traces) pcommon.Map {
				return td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Events().AppendEmpty().Attributes()
			},
		},
		{
			name: "link-attributes",
			attributes: func(td ptrace.Traces) pcommon.Map {
				return td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Links().AppendEmpty().Attributes()
			},
		},
	}
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := ptrace.NewTraces()
			td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty().SetTraceID(fromString(t, fmt.Sprintf("000000000000000%d0000000000000000", i+1)))
			attrs := tt.attributes(td)
			attrs.PutStr(tt.name, stringVal)
			err := store.WriteTraces(context.Background(), td)
			require.NoError(t, err)
			iter := store.FindTraces(context.Background(), tracestore.TraceQueryParams{
				Attributes:  attrs,
				SearchDepth: 10,
			})
			iterLength := 0
			for traces, err := range iter {
				require.NoError(t, err)
				iterLength++
				assert.Len(t, traces, 1)
				assert.Equal(t, traces[0], td)
			}
			assert.Equal(t, 1, iterLength)
		})
	}
}

func TestFindTraces_MaxTraces(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	for i := 1; i < 9; i++ {
		td := ptrace.NewTraces()
		span := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.SetTraceID(fromString(t, fmt.Sprintf("000000000000000%d0000000000000000", i)))
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now()))
		span.Attributes().PutBool("key", true)
		err := store.WriteTraces(context.Background(), td)
		require.NoError(t, err)
	}
	attrs := pcommon.NewMap()
	attrs.PutBool("key", true)
	params := tracestore.TraceQueryParams{
		SearchDepth: 5,
		Attributes:  attrs,
	}
	gotIter := store.FindTraces(context.Background(), params)
	iterLength := 0
	for traces, err := range gotIter {
		require.NoError(t, err)
		assert.Len(t, traces, 1)
		iterLength++
	}
	assert.Equal(t, 5, iterLength)
	newIter := store.FindTraces(context.Background(), params)
	iterLength = 0
	for _, err := range newIter {
		require.NoError(t, err)
		iterLength++
		if iterLength > 3 {
			break
		}
	}
	assert.Equal(t, 4, iterLength)
}

func TestFindTraces_AttributesFoundInEvents(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	td := ptrace.NewTraces()
	span := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(fromString(t, "00000000000000010000000000000000"))
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now()))
	span.Events().AppendEmpty().Attributes().PutBool("key", true)
	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)
	queryAttributes := pcommon.NewMap()
	queryAttributes.PutBool("key", true)
	params := tracestore.TraceQueryParams{
		Attributes:  queryAttributes,
		SearchDepth: 10,
	}
	gotIter := store.FindTraces(context.Background(), params)
	iterLength := 0
	for traces, err := range gotIter {
		iterLength++
		require.NoError(t, err)
		assert.Len(t, traces, 1)
		assert.Equal(t, td, traces[0])
	}
	assert.Equal(t, 1, iterLength)
}

func TestFindTraces_ErrorStatusNotMatched(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	td := ptrace.NewTraces()
	span := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(fromString(t, "00000000000000010000000000000000"))
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now()))
	span.Status().SetCode(ptrace.StatusCodeOk)
	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)
	queryAttributes := pcommon.NewMap()
	queryAttributes.PutBool(errorAttribute, true)
	params := tracestore.TraceQueryParams{
		Attributes:  queryAttributes,
		SearchDepth: 10,
	}
	gotIter := store.FindTraces(context.Background(), params)
	iterLength := 0
	for _, err := range gotIter {
		require.NoError(t, err)
		iterLength++
	}
	assert.Equal(t, 0, iterLength)
}

func TestFindTraces_ZeroSearchDepthErr(t *testing.T) {
	testZeroSearchDepth(t, func(store *Store, params tracestore.TraceQueryParams) {
		gotIter := store.FindTraces(context.Background(), params)
		iterLength := 0
		for traces, err := range gotIter {
			iterLength++
			require.ErrorContains(t, err, errInvalidSearchDepth.Error())
			assert.Nil(t, traces)
		}
		assert.Equal(t, 1, iterLength)
	})
}

func TestFindTraceIds_ZeroSearchDepth(t *testing.T) {
	testZeroSearchDepth(t, func(store *Store, params tracestore.TraceQueryParams) {
		gotIter := store.FindTraceIDs(context.Background(), params)
		iterLength := 0
		for chunk, err := range gotIter {
			iterLength++
			require.ErrorContains(t, err, errInvalidSearchDepth.Error())
			assert.Empty(t, chunk.Results)
			assert.Empty(t, chunk.NextPageToken)
		}
		assert.Equal(t, 1, iterLength)
	})
}

func testZeroSearchDepth(t *testing.T, fxn func(store *Store, params tracestore.TraceQueryParams)) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	fxn(store, tracestore.TraceQueryParams{SearchDepth: 0})
}

func TestFindTraces_SearchDepthAboveMaxTracesIsCapped(t *testing.T) {
	store, traceIDs := storeWithTraces(t, 2, 3)
	var found []pcommon.TraceID
	for traces, err := range store.FindTraces(context.Background(), tracestore.TraceQueryParams{SearchDepth: 100, Attributes: pcommon.NewMap()}) {
		require.NoError(t, err)
		for _, trace := range traces {
			found = append(found, trace.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID())
		}
	}
	// The store holds the two most recent traces; the first one was evicted.
	assert.Equal(t, []pcommon.TraceID{traceIDs[2], traceIDs[1]}, found)
}

func TestFindTraceIDs_SearchDepthAboveMaxTracesIsCapped(t *testing.T) {
	store, traceIDs := storeWithTraces(t, 2, 3)
	var found []pcommon.TraceID
	for chunk, err := range store.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{SearchDepth: 100, Attributes: pcommon.NewMap()}) {
		require.NoError(t, err)
		for _, id := range chunk.Results {
			found = append(found, id.TraceID)
		}
	}
	assert.Equal(t, []pcommon.TraceID{traceIDs[2], traceIDs[1]}, found)
}

// storeWithTraces writes count single-span traces, oldest first, to a store
// that holds at most maxTraces of them.
func storeWithTraces(t *testing.T, maxTraces uint32, count int) (*Store, []pcommon.TraceID) {
	store, err := NewStore(Configuration{MaxTraces: maxTraces}, tenancy.Options{})
	require.NoError(t, err)
	traceIDs := make([]pcommon.TraceID, count)
	for i := range traceIDs {
		traceIDs[i] = pcommon.TraceID([16]byte{byte(i + 1)})
		td := ptrace.NewTraces()
		span := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.SetTraceID(traceIDs[i])
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now()))
		require.NoError(t, store.WriteTraces(context.Background(), td))
	}
	return store, traceIDs
}

func TestFindTraces_StatusCode(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	traceId1 := fromString(t, "00000000000000010000000000000000")
	traceId2 := fromString(t, "00000000000000020000000000000000")
	traceId3 := fromString(t, "00000000000000030000000000000000")
	require.NoError(t, err)
	td := ptrace.NewTraces()
	spans := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	span1 := spans.AppendEmpty()
	span2 := spans.AppendEmpty()
	span3 := spans.AppendEmpty()
	span1.SetTraceID(traceId1)
	span1.Status().SetCode(ptrace.StatusCodeOk)
	span2.SetTraceID(traceId2)
	span2.Status().SetCode(ptrace.StatusCodeError)
	span3.SetTraceID(traceId3)
	// span3 has ptrace.StatusCodeUnset by default
	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)
	queryAttributes := pcommon.NewMap()
	queryAttributes.PutBool(errorAttribute, true)
	iter1 := store.FindTraces(context.Background(), tracestore.TraceQueryParams{
		Attributes:  queryAttributes,
		SearchDepth: 10,
	})
	iterLength := 0
	for traces, err := range iter1 {
		require.NoError(t, err)
		iterLength++
		assert.Len(t, traces, 1)
		assert.Equal(t, traceId2, traces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID())
	}
	assert.Equal(t, 1, iterLength)
	iterLength = 0
	queryAttributes.PutBool(errorAttribute, false)
	iter2 := store.FindTraces(context.Background(), tracestore.TraceQueryParams{
		Attributes:  queryAttributes,
		SearchDepth: 10,
	})
	var gotIDs []pcommon.TraceID
	for traces, err := range iter2 {
		require.NoError(t, err)
		iterLength++
		assert.Len(t, traces, 1)
		gotIDs = append(gotIDs, traces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID())
	}
	assert.Equal(t, 2, iterLength)
	assert.ElementsMatch(t, []pcommon.TraceID{traceId1, traceId3}, gotIDs)
}

func TestGetOperationsWithKind(t *testing.T) {
	tests := []struct {
		spanKind     ptrace.SpanKind
		expectedKind string
	}{
		{
			spanKind:     ptrace.SpanKindClient,
			expectedKind: "client",
		},
		{
			spanKind:     ptrace.SpanKindServer,
			expectedKind: "server",
		},
		{
			spanKind:     ptrace.SpanKindProducer,
			expectedKind: "producer",
		},
		{
			spanKind:     ptrace.SpanKindUnspecified,
			expectedKind: "",
		},
		{
			spanKind:     ptrace.SpanKindInternal,
			expectedKind: "internal",
		},
		{
			spanKind:     ptrace.SpanKindConsumer,
			expectedKind: "consumer",
		},
	}
	for _, test := range tests {
		t.Run(test.spanKind.String(), func(t *testing.T) {
			store, err := NewStore(Configuration{
				MaxTraces: 10,
			}, tenancy.Options{})
			require.NoError(t, err)
			td := ptrace.NewTraces()
			resourceSpan := td.ResourceSpans().AppendEmpty()
			resourceSpan.Resource().Attributes().PutStr(conventions.ServiceNameKey, "service-z")
			span := resourceSpan.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
			span.SetTraceID(fromString(t, "00000000000000010000000000000000"))
			span.SetName("span")
			span.SetKind(test.spanKind)
			err = store.WriteTraces(context.Background(), td)
			require.NoError(t, err)
			operations, err := store.GetOperations(context.Background(), tracestore.OperationQueryParams{
				ServiceName: "service-z",
				SpanKind:    test.expectedKind,
			})
			require.NoError(t, err)
			assert.Len(t, operations, 1)
			assert.Equal(t, operations[0].SpanKind, string(test.expectedKind))
		})
	}
}

// TestFindTracesWithoutServiceName is the behavior behind the store's
// SearchCapabilities declaration (RFC 0013): a query that omits the service name
// matches spans from every service, not none.
func TestFindTracesWithoutServiceName(t *testing.T) {
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)
	caps, err := store.SearchCapabilities(context.Background())
	require.NoError(t, err)
	assert.True(t, caps.WithoutServiceName)

	for i, service := range []string{"service-a", "service-b"} {
		td := ptrace.NewTraces()
		resourceSpan := td.ResourceSpans().AppendEmpty()
		resourceSpan.Resource().Attributes().PutStr(conventions.ServiceNameKey, service)
		span := resourceSpan.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.SetTraceID(fromString(t, fmt.Sprintf("0000000000000%03d0000000000000000", i+1)))
		span.SetName("span")
		require.NoError(t, store.WriteTraces(context.Background(), td))
	}

	query := tracestore.TraceQueryParams{Attributes: pcommon.NewMap(), SearchDepth: 10}
	var found int
	for traces, err := range store.FindTraces(context.Background(), query) {
		require.NoError(t, err)
		found += len(traces)
	}
	assert.Equal(t, 2, found, "a search with no service name must span both services")

	query.ServiceName = "service-a"
	found = 0
	for traces, err := range store.FindTraces(context.Background(), query) {
		require.NoError(t, err)
		found += len(traces)
	}
	assert.Equal(t, 1, found, "a search naming one service still filters to it")
}

func TestGetTraces_IterBreak(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	td := loadInputTraces(t, 1)
	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)
	traceID1 := fromString(t, "00000000000000010000000000000000")
	traceID2 := fromString(t, "00000000000000020000000000000000")
	iter := store.GetTraces(context.Background(), tracestore.GetTraceParams{TraceID: traceID1}, tracestore.GetTraceParams{TraceID: traceID2})
	expected := loadOutputTraces(t, 1)
	origMarshal := marshalTraces
	var copies int
	marshalTraces = func(td ptrace.Traces) ([]byte, error) {
		copies++
		return origMarshal(td)
	}
	t.Cleanup(func() { marshalTraces = origMarshal })
	var iterLength int
	for traces, err := range iter {
		iterLength++
		require.NoError(t, err)
		require.Len(t, traces, 1)
		assert.Equal(t, expected, traces[0])
		break
	}
	assert.Equal(t, 1, iterLength)
	assert.Equal(t, 1, copies, "stopping early must not copy the remaining traces")
}

func TestGetTraces_WriteBetweenResults(t *testing.T) {
	ctx := context.Background()
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)
	traceID1 := pcommon.TraceID{1}
	traceID2 := pcommon.TraceID{2}
	writeSpan := func(traceID pcommon.TraceID) {
		td := ptrace.NewTraces()
		td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty().SetTraceID(traceID)
		require.NoError(t, store.WriteTraces(ctx, td))
	}
	writeSpan(traceID1)
	writeSpan(traceID2)

	tenant := store.getTenant(tenancy.GetTenant(ctx))
	var spanCounts []int
	var traceIDs []pcommon.TraceID
	for traces, err := range store.GetTraces(ctx,
		tracestore.GetTraceParams{TraceID: pcommon.TraceID{3}},
		tracestore.GetTraceParams{TraceID: traceID1},
		tracestore.GetTraceParams{TraceID: pcommon.TraceID{4}},
		tracestore.GetTraceParams{TraceID: traceID2},
		tracestore.GetTraceParams{TraceID: traceID1},
	) {
		require.NoError(t, err)
		require.Len(t, traces, 1)
		spanCounts = append(spanCounts, traces[0].SpanCount())
		traceIDs = append(traceIDs, traces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID())
		require.True(t, tenant.mu.TryLock(), "the tenant lock must be released before yielding")
		tenant.mu.Unlock()
		if len(spanCounts) == 1 {
			writeSpan(traceID2)
		}
	}
	assert.Equal(t, []pcommon.TraceID{traceID1, traceID2, traceID1}, traceIDs)
	assert.Equal(t, []int{1, 2, 1}, spanCounts, "later traces must be copied only when requested")
}

func TestGetTraces_EvictionBetweenResults(t *testing.T) {
	ctx := context.Background()
	store, err := NewStore(Configuration{MaxTraces: 2}, tenancy.Options{})
	require.NoError(t, err)

	traceID1 := pcommon.TraceID{1}
	traceID2 := pcommon.TraceID{2}
	traceID3 := pcommon.TraceID{3}

	writeSpan := func(traceID pcommon.TraceID) {
		td := ptrace.NewTraces()
		td.ResourceSpans().AppendEmpty().
			ScopeSpans().AppendEmpty().
			Spans().AppendEmpty().SetTraceID(traceID)
		require.NoError(t, store.WriteTraces(ctx, td))
	}
	writeSpan(traceID1)
	writeSpan(traceID2)

	var traceIDs []pcommon.TraceID
	for traces, err := range store.GetTraces(ctx,
		tracestore.GetTraceParams{TraceID: traceID2},
		tracestore.GetTraceParams{TraceID: traceID1},
	) {
		require.NoError(t, err)
		require.Len(t, traces, 1)
		span := traces[0].ResourceSpans().At(0).
			ScopeSpans().At(0).Spans().At(0)
		traceIDs = append(traceIDs, span.TraceID())

		if len(traceIDs) == 1 {
			writeSpan(traceID3)
		}
	}
	assert.Equal(t, []pcommon.TraceID{traceID2, traceID1}, traceIDs,
		"eviction must not remove an already requested trace")

	var evictedResults int
	for _, err := range store.GetTraces(ctx,
		tracestore.GetTraceParams{TraceID: traceID1},
	) {
		require.NoError(t, err)
		evictedResults++
	}
	assert.Zero(t, evictedResults,
		"a new request must observe the eviction")
}

func TestWriteTraces_WriteTwoBatches(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	traceId := fromString(t, "00000000000000010000000000000000")
	td1 := ptrace.NewTraces()
	td1.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty().SetTraceID(traceId)
	err = store.WriteTraces(context.Background(), td1)
	require.NoError(t, err)
	td2 := ptrace.NewTraces()
	td2.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty().SetTraceID(traceId)
	err = store.WriteTraces(context.Background(), td2)
	require.NoError(t, err)
	tenant := store.getTenant(tenancy.GetTenant(context.Background()))
	require.NoError(t, err)
	traceIndex := tenant.ids[traceId]
	assert.Equal(t, 2, tenant.traces[traceIndex].trace.ResourceSpans().Len())
}

func TestWriteTraces_WriteTraceWithTwoResourceSpans(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	traceId := fromString(t, "00000000000000010000000000000000")
	td := ptrace.NewTraces()
	resourceSpans := td.ResourceSpans()
	scopeSpan1 := resourceSpans.AppendEmpty().ScopeSpans().AppendEmpty()
	scopeSpan1.Spans().AppendEmpty().SetTraceID(traceId)
	scopeSpan1.Spans().AppendEmpty().SetTraceID(traceId)
	scopeSpan2 := resourceSpans.AppendEmpty().ScopeSpans().AppendEmpty()
	scopeSpan2.Spans().AppendEmpty().SetTraceID(traceId)
	scopeSpan2.Spans().AppendEmpty().SetTraceID(traceId)
	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)
	tenant := store.getTenant(tenancy.GetTenant(context.Background()))
	require.NoError(t, err)
	traceIndex := tenant.ids[traceId]
	// All spans have same trace id, so output should be same as input (that is no reshuffling, effectively)
	assert.Equal(t, td, tenant.traces[traceIndex].trace)
}

// getTenant returns the storage of tenantID, creating it if needed, without
// checking the tenant list, so tests can inspect a tenant's rings.
func (st *Store) getTenant(tenantID string) *Tenant {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.getOrCreateLocked(tenantID)
}

func TestNewStore_TracesLimit(t *testing.T) {
	const maxTraces = 8
	store, err := NewStore(Configuration{
		MaxTraces: maxTraces,
	}, tenancy.Options{})
	require.NoError(t, err)
	writeTenTraces(t, store)
	tenant := store.getTenant(tenancy.GetTenant(context.Background()))
	require.NoError(t, err)
	assert.Len(t, tenant.traces, maxTraces)
	assert.Len(t, tenant.ids, maxTraces)
}

func TestNewStore_ReverseChronologicalOrder(t *testing.T) {
	const maxTraces = 8
	store, err := NewStore(Configuration{
		MaxTraces: maxTraces,
	}, tenancy.Options{})
	require.NoError(t, err)
	writeTenTraces(t, store)
	iter := store.FindTraces(context.Background(), tracestore.TraceQueryParams{
		SearchDepth: 5,
		Attributes:  pcommon.NewMap(),
	})
	// This test whether the traces are fetched in Reverse Chronological Order
	iterLength := 0
	for traces, err := range iter {
		require.NoError(t, err)
		assert.Len(t, traces, 1)
		actualTraceId := traces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID()
		assert.Equal(t, fromString(t, fmt.Sprintf("000000000000000%d0000000000000000", 9-iterLength)), actualTraceId)
		iterLength++
	}
	assert.Equal(t, 5, iterLength)
}

func TestInvalidMaxTracesErr(t *testing.T) {
	store, err := NewStore(Configuration{}, tenancy.Options{})
	require.ErrorContains(t, err, errInvalidMaxTraces.Error())
	assert.Nil(t, store)
}

func TestGetDependencies(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	traceId := fromString(t, "00000000000000010000000000000000")
	td := ptrace.NewTraces()
	resourceSpans := td.ResourceSpans().AppendEmpty()
	resourceSpans.Resource().Attributes().PutStr(conventions.ServiceNameKey, "service-x")
	span1StartTime := time.Now()
	span1 := resourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span1.SetTraceID(traceId)
	span1.SetSpanID(spanIdFromString(t, "0000000000000001"))
	span1.SetParentSpanID(spanIdFromString(t, "0000000000000003"))
	span1.SetStartTimestamp(pcommon.NewTimestampFromTime(span1StartTime))
	span1.SetEndTimestamp(pcommon.NewTimestampFromTime(span1StartTime.Add(1 * time.Second)))
	span2 := resourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span2.SetTraceID(traceId)
	span2.SetSpanID(spanIdFromString(t, "0000000000000002"))
	span2.SetParentSpanID(spanIdFromString(t, "0000000000000003"))
	span2.SetStartTimestamp(pcommon.NewTimestampFromTime(span1StartTime.Add(1 * time.Second)))
	span2.SetEndTimestamp(pcommon.NewTimestampFromTime(span1StartTime.Add(2 * time.Second)))
	newResourceSpan := td.ResourceSpans().AppendEmpty()
	newResourceSpan.Resource().Attributes().PutStr(string(conventions.ServiceNameKey), "service-y")
	span3 := newResourceSpan.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span3.SetTraceID(traceId)
	span3.SetSpanID(spanIdFromString(t, "0000000000000003"))
	span3.SetStartTimestamp(pcommon.NewTimestampFromTime(span1StartTime.Add(-2 * time.Second)))
	span3.SetEndTimestamp(pcommon.NewTimestampFromTime(span1StartTime.Add(3 * time.Second)))
	span3.SetParentSpanID(spanIdFromString(t, "0000000000000004"))
	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)
	deps, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: span1StartTime.Add(-4 * time.Second),
		EndTime:   span1StartTime.Add(5 * time.Second),
	})
	require.NoError(t, err)
	assert.Len(t, deps, 1)
	assert.Equal(t, model.DependencyLink{
		Parent:    "service-y",
		Child:     "service-x",
		CallCount: 2,
	}, deps[0])
	td2 := ptrace.NewTraces()
	resourceSpan2 := td2.ResourceSpans().AppendEmpty()
	resourceSpan2.Resource().Attributes().PutStr(string(conventions.ServiceNameKey), "service-z")
	span4 := resourceSpan2.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span4.SetTraceID(traceId)
	span4.SetSpanID(spanIdFromString(t, "0000000000000004"))
	span4.SetStartTimestamp(pcommon.NewTimestampFromTime(span1StartTime.Add(-4 * time.Second)))
	span4.SetEndTimestamp(pcommon.NewTimestampFromTime(span1StartTime.Add(5 * time.Second)))
	err = store.WriteTraces(context.Background(), td2)
	require.NoError(t, err)
	newDeps, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: span1StartTime.Add(-5 * time.Second),
		EndTime:   span1StartTime.Add(6 * time.Second),
	})
	require.NoError(t, err)
	assert.Len(t, newDeps, 2)
	newDeps2, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: span1StartTime.Add(-5 * time.Second),
	})
	require.NoError(t, err)
	assert.Len(t, newDeps2, 2)
	newDeps3, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: span1StartTime.Add(-4 * time.Second),
		EndTime:   span1StartTime.Add(5 * time.Second),
	})
	require.NoError(t, err)
	assert.Len(t, newDeps3, 2)
	emptyDeps, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: span1StartTime.Add(10 * time.Second),
		EndTime:   span1StartTime.Add(20 * time.Second),
	})
	require.NoError(t, err)
	assert.Empty(t, emptyDeps)
}

func TestGetDependencies_SameService(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	traceId := fromString(t, "00000000000000010000000000000000")
	td := ptrace.NewTraces()
	resourceSpans := td.ResourceSpans().AppendEmpty()
	resourceSpans.Resource().Attributes().PutStr(string(conventions.ServiceNameKey), "service-x")
	startTime := time.Now()
	parent := resourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	parent.SetTraceID(traceId)
	parent.SetSpanID(spanIdFromString(t, "0000000000000001"))
	parent.SetStartTimestamp(pcommon.NewTimestampFromTime(startTime))
	parent.SetEndTimestamp(pcommon.NewTimestampFromTime(startTime.Add(2 * time.Second)))
	child := resourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	child.SetTraceID(traceId)
	child.SetSpanID(spanIdFromString(t, "0000000000000002"))
	child.SetParentSpanID(spanIdFromString(t, "0000000000000001"))
	child.SetStartTimestamp(pcommon.NewTimestampFromTime(startTime))
	child.SetEndTimestamp(pcommon.NewTimestampFromTime(startTime.Add(1 * time.Second)))
	otherResourceSpans := td.ResourceSpans().AppendEmpty()
	otherResourceSpans.Resource().Attributes().PutStr(string(conventions.ServiceNameKey), "service-y")
	remoteChild := otherResourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	remoteChild.SetTraceID(traceId)
	remoteChild.SetSpanID(spanIdFromString(t, "0000000000000003"))
	remoteChild.SetParentSpanID(spanIdFromString(t, "0000000000000001"))
	remoteChild.SetStartTimestamp(pcommon.NewTimestampFromTime(startTime))
	remoteChild.SetEndTimestamp(pcommon.NewTimestampFromTime(startTime.Add(1 * time.Second)))
	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)
	deps, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: startTime.Add(-1 * time.Second),
		EndTime:   startTime.Add(3 * time.Second),
	})
	require.NoError(t, err)
	assert.Equal(t, []model.DependencyLink{{
		Parent:    "service-x",
		Child:     "service-y",
		CallCount: 1,
	}}, deps)
}

func TestGetDependencies_Err(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	startTime := time.Now()
	deps, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: startTime,
		EndTime:   startTime.Add(-1 * time.Second),
	})
	require.ErrorContains(t, err, "end time must be greater than start time")
	assert.Nil(t, deps)
	deps, err = store.GetDependencies(context.Background(), depstore.QueryParameters{})
	require.ErrorContains(t, err, "start time is required")
	assert.Nil(t, deps)
}

func TestGetDependencies_EmptyParentSpanId(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	td := ptrace.NewTraces()
	span := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(fromString(t, "00000000000000010000000000000000"))
	startTime := time.Now()
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(startTime))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(startTime.Add(1 * time.Second)))
	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)
	deps, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: startTime.Add(-1 * time.Second),
		EndTime:   startTime.Add(2 * time.Second),
	})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestGetDependencies_WrongSpanId(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 10,
	}, tenancy.Options{})
	require.NoError(t, err)
	td := ptrace.NewTraces()
	span := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(fromString(t, "00000000000000010000000000000000"))
	startTime := time.Now()
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(startTime))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(startTime.Add(1 * time.Second)))
	span.SetSpanID(spanIdFromString(t, "0000000000000002"))
	err = store.WriteTraces(context.Background(), td)
	require.NoError(t, err)
	deps, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: startTime.Add(-1 * time.Second),
		EndTime:   startTime.Add(2 * time.Second),
	})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

// The store returns the links that each fixture of RFC 0023 states, among them
// a link from a service to itself and a link to a callee that reports no spans.
func TestGetDependencies_ServiceHopsFixtures(t *testing.T) {
	for _, name := range fixtures.Names() {
		t.Run(name, func(t *testing.T) {
			traces, err := fixtures.ReadTraces(name)
			require.NoError(t, err)
			expected, err := fixtures.ReadExpected(name)
			require.NoError(t, err)
			if expected.Links == nil {
				t.Skip("the fixture states no links")
			}
			var expectedLinks []model.DependencyLink
			for _, link := range expected.Links {
				expectedLinks = append(expectedLinks, model.DependencyLink{
					Parent:    link.Caller[0],
					Child:     link.Callee[0],
					CallCount: uint64(link.Hops),
				})
			}

			store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
			require.NoError(t, err)
			require.NoError(t, store.WriteTraces(context.Background(), traces))
			links, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
				StartTime: time.Unix(1, 0),
			})
			require.NoError(t, err)
			assert.Equal(t, expectedLinks, links)
		})
	}
}

// While the gate is disabled, the store counts a call only where a span and its
// parent have different service names. F02-boundaries then loses the four
// calls inside service A and the call to the callee E, which reports no spans.
func TestGetDependencies_DependencyGraphGateDisabled(t *testing.T) {
	testutils.SetFeatureGate(t, servicehops.DependencyGraphGate, false)
	traces, err := fixtures.ReadTraces("F02-boundaries")
	require.NoError(t, err)
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)
	require.NoError(t, store.WriteTraces(context.Background(), traces))

	links, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: time.Unix(1, 0),
	})

	require.NoError(t, err)
	assert.ElementsMatch(t, []model.DependencyLink{
		{Parent: "A", Child: "B", CallCount: 2},
		{Parent: "A", Child: "C", CallCount: 2},
	}, links)

	// The trace of the fixture ended before this window starts.
	links, err = store.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: time.Now(),
	})
	require.NoError(t, err)
	assert.Empty(t, links)
}

func TestGetDependencies_DelimiterCollision(t *testing.T) {
	now := time.Now()
	expected := []model.DependencyLink{
		{Parent: "a&&&b", Child: "c", CallCount: 1},
		{Parent: "a", Child: "b&&&c", CallCount: 1},
	}

	buildCollisionTrace := func(
		traceID pcommon.TraceID,
		parentSpanID, childSpanID pcommon.SpanID,
		parentService, childService string,
		ts time.Time,
	) ptrace.Traces {
		td := ptrace.NewTraces()

		rsParent := td.ResourceSpans().AppendEmpty()
		rsParent.Resource().Attributes().PutStr(conventions.ServiceNameKey, parentService)
		pSpan := rsParent.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		pSpan.SetTraceID(traceID)
		pSpan.SetSpanID(parentSpanID)
		pSpan.SetName("op-parent")
		pSpan.SetStartTimestamp(pcommon.NewTimestampFromTime(ts))
		pSpan.SetEndTimestamp(pcommon.NewTimestampFromTime(ts.Add(time.Second)))

		rsChild := td.ResourceSpans().AppendEmpty()
		rsChild.Resource().Attributes().PutStr(conventions.ServiceNameKey, childService)
		cSpan := rsChild.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		cSpan.SetTraceID(traceID)
		cSpan.SetSpanID(childSpanID)
		cSpan.SetParentSpanID(parentSpanID)
		cSpan.SetName("op-child")
		cSpan.SetStartTimestamp(pcommon.NewTimestampFromTime(ts))
		cSpan.SetEndTimestamp(pcommon.NewTimestampFromTime(ts.Add(time.Second)))

		return td
	}

	for _, gateEnabled := range []bool{false, true} {
		name := "serviceHopsDisabled"
		if gateEnabled {
			name = "serviceHopsEnabled"
		}
		t.Run(name, func(t *testing.T) {
			testutils.SetFeatureGate(t, servicehops.DependencyGraphGate, gateEnabled)
			store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
			require.NoError(t, err)

			t1 := buildCollisionTrace(
				fromString(t, "00000000000000010000000000000000"),
				spanIdFromString(t, "0000000000000001"),
				spanIdFromString(t, "0000000000000002"),
				"a&&&b", "c", now,
			)
			t2 := buildCollisionTrace(
				fromString(t, "00000000000000020000000000000000"),
				spanIdFromString(t, "0000000000000003"),
				spanIdFromString(t, "0000000000000004"),
				"a", "b&&&c", now,
			)
			require.NoError(t, store.WriteTraces(context.Background(), t1))
			require.NoError(t, store.WriteTraces(context.Background(), t2))

			links, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
				StartTime: now.Add(-time.Minute),
				EndTime:   now.Add(time.Minute),
			})
			require.NoError(t, err)
			assert.ElementsMatch(t, expected, links)
		})
	}
}

func TestGetDependencies_TimeRangeFiltering(t *testing.T) {
	newTraceWithRPC := func(t *testing.T, traceIDStr string, parentStart, parentEnd, childStart, childEnd time.Time) ptrace.Traces {
		td := ptrace.NewTraces()
		rsA := td.ResourceSpans().AppendEmpty()
		rsA.Resource().Attributes().PutStr(conventions.ServiceNameKey, "service-a")
		spanA := rsA.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		spanA.SetTraceID(fromString(t, traceIDStr))
		spanA.SetSpanID(spanIdFromString(t, "0000000000000001"))
		spanA.SetStartTimestamp(pcommon.NewTimestampFromTime(parentStart))
		spanA.SetEndTimestamp(pcommon.NewTimestampFromTime(parentEnd))

		rsB := td.ResourceSpans().AppendEmpty()
		rsB.Resource().Attributes().PutStr(conventions.ServiceNameKey, "service-b")
		spanB := rsB.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		spanB.SetTraceID(fromString(t, traceIDStr))
		spanB.SetSpanID(spanIdFromString(t, "0000000000000002"))
		spanB.SetParentSpanID(spanIdFromString(t, "0000000000000001"))
		spanB.SetStartTimestamp(pcommon.NewTimestampFromTime(childStart))
		spanB.SetEndTimestamp(pcommon.NewTimestampFromTime(childEnd))
		return td
	}

	baseTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	queryStart := baseTime.Add(5 * time.Second)
	queryEnd := baseTime.Add(25 * time.Second)

	expectedLink := []model.DependencyLink{{
		Parent:    "service-a",
		Child:     "service-b",
		CallCount: 1,
	}}

	tests := []struct {
		name        string
		traceID     string
		parentStart time.Time
		parentEnd   time.Time
		childStart  time.Time
		childEnd    time.Time
		query       depstore.QueryParameters
		wantDeps    []model.DependencyLink
	}{
		{
			name:        "trace extending before query start, with span starting inside",
			traceID:     "00000000000000010000000000000001",
			parentStart: baseTime,
			parentEnd:   baseTime.Add(30 * time.Second),
			childStart:  baseTime.Add(10 * time.Second),
			childEnd:    baseTime.Add(20 * time.Second),
			query:       depstore.QueryParameters{StartTime: queryStart, EndTime: queryEnd},
			wantDeps:    expectedLink,
		},
		{
			name:        "trace extending beyond query end, with span starting inside",
			traceID:     "00000000000000010000000000000002",
			parentStart: baseTime.Add(6 * time.Second),
			parentEnd:   baseTime.Add(40 * time.Second),
			childStart:  baseTime.Add(10 * time.Second),
			childEnd:    baseTime.Add(35 * time.Second),
			query:       depstore.QueryParameters{StartTime: queryStart, EndTime: queryEnd},
			wantDeps:    expectedLink,
		},
		{
			name:        "trace fully contained within query interval",
			traceID:     "00000000000000010000000000000003",
			parentStart: baseTime.Add(6 * time.Second),
			parentEnd:   baseTime.Add(24 * time.Second),
			childStart:  baseTime.Add(10 * time.Second),
			childEnd:    baseTime.Add(20 * time.Second),
			query:       depstore.QueryParameters{StartTime: queryStart, EndTime: queryEnd},
			wantDeps:    expectedLink,
		},
		{
			name:        "trace extending across query interval but no span starts inside",
			traceID:     "00000000000000010000000000000004",
			parentStart: baseTime,
			parentEnd:   baseTime.Add(30 * time.Second),
			childStart:  baseTime.Add(1 * time.Second),
			childEnd:    baseTime.Add(2 * time.Second),
			query:       depstore.QueryParameters{StartTime: queryStart, EndTime: queryEnd},
			wantDeps:    nil,
		},
		{
			name:        "trace entirely before query interval",
			traceID:     "00000000000000010000000000000005",
			parentStart: baseTime.Add(-30 * time.Second),
			parentEnd:   baseTime.Add(-5 * time.Second),
			childStart:  baseTime.Add(-25 * time.Second),
			childEnd:    baseTime.Add(-10 * time.Second),
			query:       depstore.QueryParameters{StartTime: queryStart, EndTime: queryEnd},
			wantDeps:    nil,
		},
		{
			name:        "trace entirely after query interval",
			traceID:     "00000000000000010000000000000006",
			parentStart: baseTime.Add(30 * time.Second),
			parentEnd:   baseTime.Add(50 * time.Second),
			childStart:  baseTime.Add(35 * time.Second),
			childEnd:    baseTime.Add(45 * time.Second),
			query:       depstore.QueryParameters{StartTime: queryStart, EndTime: queryEnd},
			wantDeps:    nil,
		},
		{
			name:        "open-ended query with zero EndTime",
			traceID:     "00000000000000010000000000000007",
			parentStart: baseTime.Add(10 * time.Second),
			parentEnd:   baseTime.Add(50 * time.Second),
			childStart:  baseTime.Add(12 * time.Second),
			childEnd:    baseTime.Add(20 * time.Second),
			query:       depstore.QueryParameters{StartTime: queryStart},
			wantDeps:    expectedLink,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
			require.NoError(t, err)

			td := newTraceWithRPC(t, tc.traceID, tc.parentStart, tc.parentEnd, tc.childStart, tc.childEnd)
			require.NoError(t, store.WriteTraces(context.Background(), td))

			deps, err := store.GetDependencies(context.Background(), tc.query)
			require.NoError(t, err)
			if tc.wantDeps == nil {
				assert.Empty(t, deps)
			} else {
				assert.Equal(t, tc.wantDeps, deps)
			}
		})
	}
}

func writeTenTraces(t *testing.T, store *Store) {
	for i := 1; i < 10; i++ {
		traceID := fromString(t, fmt.Sprintf("000000000000000%d0000000000000000", i))
		traces := ptrace.NewTraces()
		traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty().SetTraceID(traceID)
		err := store.WriteTraces(context.Background(), traces)
		require.NoError(t, err)
	}
}

func fromString(t *testing.T, dbTraceId string) pcommon.TraceID {
	var traceId [16]byte
	traceBytes, err := hex.DecodeString(dbTraceId)
	require.NoError(t, err)
	copy(traceId[:], traceBytes)
	return traceId
}

func spanIdFromString(t *testing.T, dbTraceId string) pcommon.SpanID {
	var spanId [8]byte
	spanIdBytes, err := hex.DecodeString(dbTraceId)
	require.NoError(t, err)
	copy(spanId[:], spanIdBytes)
	return spanId
}

func testTraces(t *testing.T, expectedTraces ptrace.Traces, actualTraces ptrace.Traces) {
	if !assert.Equal(t, expectedTraces, actualTraces) {
		marshaller := ptrace.JSONMarshaler{}
		actualTd, err := marshaller.MarshalTraces(actualTraces)
		require.NoError(t, err)
		writeActualData(t, "traces", actualTd)
	}
}

func writeActualData(t *testing.T, name string, data []byte) {
	var prettyJson bytes.Buffer
	err := json.Indent(&prettyJson, data, "", "  ")
	require.NoError(t, err)
	path := "fixtures/actual_" + name + ".json"
	err = os.WriteFile(path, prettyJson.Bytes(), 0o644)
	require.NoError(t, err)
	t.Log("Saved the actual " + name + " to " + path)
}

func loadInputTraces(t *testing.T, i int) ptrace.Traces {
	return loadTraces(t, fmt.Sprintf("fixtures/otel_traces_%02d.json", i))
}

func loadOutputTraces(t *testing.T, i int) ptrace.Traces {
	return loadTraces(t, fmt.Sprintf("fixtures/db_traces_%02d.json", i))
}

func loadTraces(t *testing.T, name string) ptrace.Traces {
	unmarshller := ptrace.JSONUnmarshaler{}
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	td, err := unmarshller.UnmarshalTraces(data)
	require.NoError(t, err)
	return td
}

func TestFindTraces_OTLPFields(t *testing.T) {
	store, err := NewStore(Configuration{
		MaxTraces: 100,
	}, tenancy.Options{})
	require.NoError(t, err)

	traceID1 := fromString(t, "00000000000000010000000000000000")
	traceID2 := fromString(t, "00000000000000020000000000000000")
	traceID3 := fromString(t, "00000000000000030000000000000000")
	traceID4 := fromString(t, "00000000000000040000000000000000")
	traceID5 := fromString(t, "00000000000000050000000000000000")

	// Trace 1: ERROR status, SERVER kind, scope "my-scope" v1.0.0, resource.deployment.environment=production
	td1 := ptrace.NewTraces()
	rs1 := td1.ResourceSpans().AppendEmpty()
	rs1.Resource().Attributes().PutStr(conventions.ServiceNameKey, "service1")
	rs1.Resource().Attributes().PutStr("deployment.environment", "production")
	ss1 := rs1.ScopeSpans().AppendEmpty()
	ss1.Scope().SetName("my-scope")
	ss1.Scope().SetVersion("1.0.0")
	span1 := ss1.Spans().AppendEmpty()
	span1.SetTraceID(traceID1)
	span1.SetSpanID(spanIdFromString(t, "0000000000000001"))
	span1.SetName("operation1")
	span1.SetKind(ptrace.SpanKindServer)
	span1.Status().SetCode(ptrace.StatusCodeError)
	span1.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now()))
	span1.SetEndTimestamp(pcommon.NewTimestampFromTime(time.Now().Add(time.Second)))

	// Trace 2: OK status, CLIENT kind, scope "other-scope" v2.0.0, resource.deployment.environment=staging
	td2 := ptrace.NewTraces()
	rs2 := td2.ResourceSpans().AppendEmpty()
	rs2.Resource().Attributes().PutStr(conventions.ServiceNameKey, "service2")
	rs2.Resource().Attributes().PutStr("deployment.environment", "staging")
	ss2 := rs2.ScopeSpans().AppendEmpty()
	ss2.Scope().SetName("other-scope")
	ss2.Scope().SetVersion("2.0.0")
	span2 := ss2.Spans().AppendEmpty()
	span2.SetTraceID(traceID2)
	span2.SetSpanID(spanIdFromString(t, "0000000000000002"))
	span2.SetName("operation2")
	span2.SetKind(ptrace.SpanKindClient)
	span2.Status().SetCode(ptrace.StatusCodeOk)
	span2.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now()))
	span2.SetEndTimestamp(pcommon.NewTimestampFromTime(time.Now().Add(time.Second)))

	// Trace 3: PRODUCER kind with UNSET status
	td3 := ptrace.NewTraces()
	rs3 := td3.ResourceSpans().AppendEmpty()
	rs3.Resource().Attributes().PutStr(conventions.ServiceNameKey, "service3")
	ss3 := rs3.ScopeSpans().AppendEmpty()
	span3 := ss3.Spans().AppendEmpty()
	span3.SetTraceID(traceID3)
	span3.SetSpanID(spanIdFromString(t, "0000000000000003"))
	span3.SetName("operation3")
	span3.SetKind(ptrace.SpanKindProducer)
	span3.Status().SetCode(ptrace.StatusCodeUnset)
	span3.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now()))
	span3.SetEndTimestamp(pcommon.NewTimestampFromTime(time.Now().Add(time.Second)))

	// Trace 4: CONSUMER kind with UNSET status
	td4 := ptrace.NewTraces()
	rs4 := td4.ResourceSpans().AppendEmpty()
	rs4.Resource().Attributes().PutStr(conventions.ServiceNameKey, "service4")
	ss4 := rs4.ScopeSpans().AppendEmpty()
	span4 := ss4.Spans().AppendEmpty()
	span4.SetTraceID(traceID4)
	span4.SetSpanID(spanIdFromString(t, "0000000000000004"))
	span4.SetName("operation4")
	span4.SetKind(ptrace.SpanKindConsumer)
	span4.Status().SetCode(ptrace.StatusCodeUnset)
	span4.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now()))
	span4.SetEndTimestamp(pcommon.NewTimestampFromTime(time.Now().Add(time.Second)))

	// Trace 5: INTERNAL kind with UNSET status
	td5 := ptrace.NewTraces()
	rs5 := td5.ResourceSpans().AppendEmpty()
	rs5.Resource().Attributes().PutStr(conventions.ServiceNameKey, "service5")
	ss5 := rs5.ScopeSpans().AppendEmpty()
	span5 := ss5.Spans().AppendEmpty()
	span5.SetTraceID(traceID5)
	span5.SetSpanID(spanIdFromString(t, "0000000000000005"))
	span5.SetName("operation5")
	span5.SetKind(ptrace.SpanKindInternal)
	span5.Status().SetCode(ptrace.StatusCodeUnset)
	span5.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now()))
	span5.SetEndTimestamp(pcommon.NewTimestampFromTime(time.Now().Add(time.Second)))

	// Write traces
	err = store.WriteTraces(context.Background(), td1)
	require.NoError(t, err)
	err = store.WriteTraces(context.Background(), td2)
	require.NoError(t, err)
	err = store.WriteTraces(context.Background(), td3)
	require.NoError(t, err)
	err = store.WriteTraces(context.Background(), td4)
	require.NoError(t, err)
	err = store.WriteTraces(context.Background(), td5)
	require.NoError(t, err)

	tests := []struct {
		name           string
		queryAttrs     map[string]string
		expectedTraces int
		expectedIDs    []pcommon.TraceID
	}{
		{
			name:           "Filter by span.status=ERROR",
			queryAttrs:     map[string]string{"span.status": "ERROR"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID1},
		},
		{
			name:           "Filter by span.status=OK",
			queryAttrs:     map[string]string{"span.status": "OK"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID2},
		},
		{
			name:           "Filter by span.status=UNSET",
			queryAttrs:     map[string]string{"span.status": "UNSET"},
			expectedTraces: 3,
			expectedIDs:    []pcommon.TraceID{traceID5, traceID4, traceID3},
		},
		{
			name:           "Filter by span.kind=SERVER",
			queryAttrs:     map[string]string{"span.kind": "SERVER"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID1},
		},
		{
			name:           "Filter by span.kind=CLIENT",
			queryAttrs:     map[string]string{"span.kind": "CLIENT"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID2},
		},
		{
			name:           "Filter by span.kind=PRODUCER",
			queryAttrs:     map[string]string{"span.kind": "PRODUCER"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID3},
		},
		{
			name:           "Filter by span.kind=CONSUMER",
			queryAttrs:     map[string]string{"span.kind": "CONSUMER"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID4},
		},
		{
			name:           "Filter by span.kind=INTERNAL",
			queryAttrs:     map[string]string{"span.kind": "INTERNAL"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID5},
		},
		{
			name:           "Filter by span.kind=UNSPECIFIED (no match)",
			queryAttrs:     map[string]string{"span.kind": "UNSPECIFIED"},
			expectedTraces: 0,
			expectedIDs:    []pcommon.TraceID{},
		},
		{
			name:           "Filter by span.kind=INVALID (default/unknown)",
			queryAttrs:     map[string]string{"span.kind": "INVALID"},
			expectedTraces: 0,
			expectedIDs:    []pcommon.TraceID{},
		},
		{
			name:           "Filter by scope.name=my-scope",
			queryAttrs:     map[string]string{"scope.name": "my-scope"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID1},
		},
		{
			name:           "Filter by scope.name=other-scope",
			queryAttrs:     map[string]string{"scope.name": "other-scope"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID2},
		},
		{
			name:           "Filter by scope.name (no match)",
			queryAttrs:     map[string]string{"scope.name": "nonexistent"},
			expectedTraces: 0,
			expectedIDs:    []pcommon.TraceID{},
		},
		{
			name:           "Filter by scope.version=1.0.0",
			queryAttrs:     map[string]string{"scope.version": "1.0.0"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID1},
		},
		{
			name:           "Filter by scope.version=2.0.0",
			queryAttrs:     map[string]string{"scope.version": "2.0.0"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID2},
		},
		{
			name:           "Filter by scope.version (no match)",
			queryAttrs:     map[string]string{"scope.version": "99.0.0"},
			expectedTraces: 0,
			expectedIDs:    []pcommon.TraceID{},
		},
		{
			name:           "Filter by resource.deployment.environment=production",
			queryAttrs:     map[string]string{"resource.deployment.environment": "production"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID1},
		},
		{
			name:           "Filter by resource.deployment.environment=staging",
			queryAttrs:     map[string]string{"resource.deployment.environment": "staging"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID2},
		},
		{
			name:           "Filter by resource.deployment.environment (no match)",
			queryAttrs:     map[string]string{"resource.deployment.environment": "development"},
			expectedTraces: 0,
			expectedIDs:    []pcommon.TraceID{},
		},
		{
			name:           "Combined: span.status=ERROR AND span.kind=SERVER",
			queryAttrs:     map[string]string{"span.status": "ERROR", "span.kind": "SERVER"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID1},
		},
		{
			name:           "No match: span.status=ERROR AND span.kind=CLIENT",
			queryAttrs:     map[string]string{"span.status": "ERROR", "span.kind": "CLIENT"},
			expectedTraces: 0,
			expectedIDs:    []pcommon.TraceID{},
		},
		{
			name:           "Combined: scope.name AND scope.version",
			queryAttrs:     map[string]string{"scope.name": "my-scope", "scope.version": "1.0.0"},
			expectedTraces: 1,
			expectedIDs:    []pcommon.TraceID{traceID1},
		},
		{
			name:           "No OTLP filters (backward compatibility)",
			queryAttrs:     map[string]string{},
			expectedTraces: 5,
			expectedIDs:    []pcommon.TraceID{traceID5, traceID4, traceID3, traceID2, traceID1}, // Reverse chronological
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attrs := pcommon.NewMap()
			for k, v := range tt.queryAttrs {
				attrs.PutStr(k, v)
			}

			query := tracestore.TraceQueryParams{
				Attributes:  attrs,
				SearchDepth: 100,
			}

			iter := store.FindTraces(context.Background(), query)
			var foundTraces []ptrace.Traces
			for traces, err := range iter {
				require.NoError(t, err)
				foundTraces = append(foundTraces, traces...)
			}

			assert.Len(t, foundTraces, tt.expectedTraces,
				"query: %v", tt.queryAttrs)

			if tt.expectedTraces > 0 {
				for i, expectedID := range tt.expectedIDs {
					actualID := foundTraces[i].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID()
					assert.Equal(t, expectedID, actualID)
				}
			}
		})
	}
}

// storeOneSpan writes a single span carrying attr=value and returns its trace ID.
func storeOneSpan(t *testing.T, store *Store, attr, value string) pcommon.TraceID {
	t.Helper()
	traceID := fromString(t, "00000000000000010000000000000000")
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(string(conventions.ServiceNameKey), "svc")
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(traceID)
	span.SetSpanID(pcommon.SpanID([8]byte{1}))
	span.SetName("op")
	span.Attributes().PutStr(attr, value)
	require.NoError(t, store.WriteTraces(context.Background(), td))
	return traceID
}

// firstSpanAttr reads attr off the first span of the first yielded chunk. The
// parameter is iter.Seq2[[]ptrace.Traces, error] written out, so that this file
// does not import "iter" and shadow it with the local variables of that name in
// the tests above.
func firstSpanAttr(t *testing.T, seq func(func([]ptrace.Traces, error) bool), attr string) string {
	t.Helper()
	for traces, err := range seq {
		require.NoError(t, err)
		require.NotEmpty(t, traces)
		v, ok := traces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Attributes().Get(attr)
		require.True(t, ok)
		return v.Str()
	}
	t.Fatal("iterator yielded nothing")
	return ""
}

// A reader that mutates what it received must not affect the stored trace. This
// is the v2 equivalent of the v1 store's TestStoreGetAndMutateTrace, which was
// removed together with the v1 implementation; adjusters and query interceptors
// both modify traces in place, so the store has to hand out copies.
func TestGetTraces_MutatingReaderDoesNotCorruptStore(t *testing.T) {
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)
	traceID := storeOneSpan(t, store, "secret", "original")
	query := tracestore.GetTraceParams{TraceID: traceID}

	for traces, err := range store.GetTraces(context.Background(), query) {
		require.NoError(t, err)
		traces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).
			Attributes().PutStr("secret", "mutated")
	}

	assert.Equal(t, "original",
		firstSpanAttr(t, store.GetTraces(context.Background(), query), "secret"),
		"GetTraces must yield a copy, not the stored trace")
}

// A failure to copy must surface as an iterator error rather than leaking a
// reference to the stored trace.
func TestCloneTraceFailurePropagates(t *testing.T) {
	errCopy := errors.New("boom")
	for _, tt := range []struct {
		name  string
		setup func(t *testing.T)
	}{
		{
			name: "marshal fails",
			setup: func(t *testing.T) {
				orig := marshalTraces
				marshalTraces = func(ptrace.Traces) ([]byte, error) { return nil, errCopy }
				t.Cleanup(func() { marshalTraces = orig })
			},
		},
		{
			name: "unmarshal fails",
			setup: func(t *testing.T) {
				orig := unmarshalTraces
				unmarshalTraces = func([]byte) (ptrace.Traces, error) {
					return ptrace.Traces{}, errCopy
				}
				t.Cleanup(func() { unmarshalTraces = orig })
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
			require.NoError(t, err)
			traceID := storeOneSpan(t, store, "secret", "original")
			tt.setup(t)

			assertYieldsError := func(seq func(func([]ptrace.Traces, error) bool)) {
				var got error
				for traces, err := range seq {
					got = err
					assert.Nil(t, traces)
				}
				require.ErrorIs(t, got, errCopy)
				require.ErrorContains(t, got, "cannot copy stored trace")
				tenant := store.getTenant("")
				locked := tenant.mu.TryLock()
				if locked {
					tenant.mu.Unlock()
				}
				assert.True(t, locked, "copy errors must release the tenant lock")
			}

			assertYieldsError(store.GetTraces(context.Background(),
				tracestore.GetTraceParams{TraceID: traceID}))
			assertYieldsError(store.FindTraces(context.Background(), tracestore.TraceQueryParams{
				ServiceName: "svc",
				SearchDepth: 10,
				Attributes:  pcommon.NewMap(),
			}))
		})
	}
}

// A bytes-valued attribute must be copied too, not merely handed over as a slice
// sharing the store's backing array. ptrace.Traces.CopyTo does the latter, so
// this is the case that rules it out as the copy mechanism.
func TestGetTraces_MutatingBytesAttributeDoesNotCorruptStore(t *testing.T) {
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)
	traceID := fromString(t, "00000000000000010000000000000000")
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(string(conventions.ServiceNameKey), "svc")
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(traceID)
	span.SetSpanID(pcommon.SpanID([8]byte{1}))
	span.Attributes().PutEmptyBytes("blob").FromRaw([]byte{1, 2, 3})
	require.NoError(t, store.WriteTraces(context.Background(), td))

	query := tracestore.GetTraceParams{TraceID: traceID}
	readBlob := func() []byte {
		for traces, err := range store.GetTraces(context.Background(), query) {
			require.NoError(t, err)
			v, ok := traces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).
				Attributes().Get("blob")
			require.True(t, ok)
			return v.Bytes().AsRaw()
		}
		t.Fatal("iterator yielded nothing")
		return nil
	}

	require.Equal(t, []byte{1, 2, 3}, readBlob())

	// Mutate the bytes in place through the public ByteSlice API.
	for traces, err := range store.GetTraces(context.Background(), query) {
		require.NoError(t, err)
		v, ok := traces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).
			Attributes().Get("blob")
		require.True(t, ok)
		v.Bytes().SetAt(0, 99)
	}

	assert.Equal(t, []byte{1, 2, 3}, readBlob(),
		"stored bytes must not share a backing array with what GetTraces yields")
}

func TestFindTraces_MutatingReaderDoesNotCorruptStore(t *testing.T) {
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)
	traceID := storeOneSpan(t, store, "secret", "original")
	query := tracestore.TraceQueryParams{
		ServiceName: "svc",
		SearchDepth: 10,
		Attributes:  pcommon.NewMap(),
	}

	for traces, err := range store.FindTraces(context.Background(), query) {
		require.NoError(t, err)
		traces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).
			Attributes().PutStr("secret", "mutated")
	}

	assert.Equal(t, "original",
		firstSpanAttr(t, store.FindTraces(context.Background(), query), "secret"),
		"FindTraces must yield a copy, not the stored trace")
	// The stored trace is still findable by its original attribute value.
	assert.Equal(t, "original", firstSpanAttr(t, store.GetTraces(context.Background(),
		tracestore.GetTraceParams{TraceID: traceID}), "secret"))
}
