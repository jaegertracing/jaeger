// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2018 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

type MemStorageIntegrationTestSuite struct {
	StorageIntegration
	logger         *zap.Logger
	tenancyOptions tenancy.Options
}

func (s *MemStorageIntegrationTestSuite) initialize(t *testing.T) {
	s.logger, _ = testutils.NewLogger()
	telset := telemetry.NoopSettings()
	telset.Logger = s.logger

	f, err := memory.NewFactory(memory.Configuration{MaxTraces: 10000}, telset, s.tenancyOptions)
	require.NoError(t, err)
	traceReader, err := f.CreateTraceReader()
	require.NoError(t, err)
	traceWriter, err := f.CreateTraceWriter()
	require.NoError(t, err)

	s.SamplingStore = memory.NewSamplingStore(2)
	s.TraceReader = traceReader
	s.TraceWriter = traceWriter
	s.Capabilities = capabilities.
		Memory().
		WithoutTraceSummaries()

	// The store computes dependencies from its traces and has no DependencyWriter.
	s.DependencyReader, err = f.CreateDependencyReader()
	require.NoError(t, err)

	s.CleanUp = s.initialize
}

func TestMemoryStorage(t *testing.T) {
	SkipUnlessEnv(t, StorageMemory)
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	s := &MemStorageIntegrationTestSuite{}
	s.initialize(t)
	s.RunAll(t)
}

// TestMemoryStorageTenancy is not part of the shared corpus, because the
// memory store is the only backend that separates tenants.
func TestMemoryStorageTenancy(t *testing.T) {
	SkipUnlessEnv(t, StorageMemory)
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	s := &MemStorageIntegrationTestSuite{
		tenancyOptions: tenancy.Options{
			Enabled: true,
			Tenants: []string{"a", "b"},
		},
	}
	s.initialize(t)

	traceID := pcommon.TraceID{0xa}
	td := ptrace.NewTraces()
	resource := td.ResourceSpans().AppendEmpty()
	resource.Resource().Attributes().PutStr("service.name", "tenancy-test")
	span := resource.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(traceID)
	span.SetSpanID(pcommon.SpanID{1})
	span.SetName("operation")
	getTrace := func(ctx context.Context) ([]ptrace.Traces, error) {
		return jiter.FlattenWithErrors(s.TraceReader.GetTraces(ctx, tracestore.GetTraceParams{TraceID: traceID}))
	}

	ctxA := tenancy.WithTenant(context.Background(), "a")
	ctxB := tenancy.WithTenant(context.Background(), "b")
	require.NoError(t, s.TraceWriter.WriteTraces(ctxA, td))

	traces, err := getTrace(ctxA)
	require.NoError(t, err)
	assert.Equal(t, 1, spanCount(traces), "a tenant reads its own spans")
	traces, err = getTrace(ctxB)
	require.NoError(t, err)
	assert.Zero(t, spanCount(traces), "a tenant does not read the spans of another tenant")

	rejectedCalls := []struct {
		name          string
		ctx           context.Context
		expectedError string
	}{
		{
			name:          "no tenant",
			ctx:           context.Background(),
			expectedError: "no tenant in the call, but multi_tenancy is enabled",
		},
		{
			name:          "tenant outside the tenant list",
			ctx:           tenancy.WithTenant(context.Background(), "c"),
			expectedError: `tenant is not in the configured tenant list: "c"`,
		},
	}
	for _, test := range rejectedCalls {
		t.Run(test.name, func(t *testing.T) {
			_, err := getTrace(test.ctx)
			require.ErrorContains(t, err, test.expectedError, "query")

			err = s.TraceWriter.WriteTraces(test.ctx, td)
			require.ErrorContains(t, err, test.expectedError, "write")
		})
	}
}
