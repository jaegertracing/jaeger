// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap/zaptest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/storage/integration"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/ports"
)

// tenancyHeader is the default header of the multi_tenancy block, which the
// tenancy configuration files do not override.
const tenancyHeader = "x-tenant"

// tenantClient sends spans and queries to the jaeger binary as one tenant.
type tenantClient struct {
	writer *traceWriter
	reader *traceReader
}

// newTenantClient returns a client that sends the tenancy header with the
// given tenant, or no tenancy header when the tenant is empty.
func newTenantClient(t *testing.T, tenant string) tenantClient {
	var headers map[string]string
	if tenant != "" {
		headers = map[string]string{tenancyHeader: tenant}
	}
	logger := zaptest.NewLogger(t)
	writer, err := createTraceWriter(logger, otlpPort, headers)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	reader, err := createTraceReader(logger, ports.QueryGRPC, headers)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	return tenantClient{
		writer: writer,
		reader: reader,
	}
}

func (c tenantClient) writeTrace(traceID pcommon.TraceID) error {
	td := ptrace.NewTraces()
	resource := td.ResourceSpans().AppendEmpty()
	resource.Resource().Attributes().PutStr("service.name", "tenancy-test")
	span := resource.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(traceID)
	span.SetSpanID(pcommon.SpanID{1})
	span.SetName("operation")
	now := time.Now()
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(now))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(now.Add(time.Millisecond)))
	return c.writer.WriteTraces(context.Background(), td)
}

// countSpans queries each trace ID in a request of its own, because
// traceReader.GetTraces stops at the first trace that is not found, and a count
// of zero would then say nothing about the trace IDs after it.
func (c tenantClient) countSpans(t require.TestingT, traceIDs ...pcommon.TraceID) int {
	count := 0
	for _, traceID := range traceIDs {
		query := tracestore.GetTraceParams{TraceID: traceID}
		traces, err := jiter.FlattenWithErrors(c.reader.GetTraces(context.Background(), query))
		require.NoError(t, err)
		for _, trace := range traces {
			count += trace.SpanCount()
		}
	}
	return count
}

func TestTenancyWithMemory(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageMemoryV2)

	s := &E2EStorageIntegration{
		ConfigFile:         "../../config.yaml",
		ConfigOverlays:     []string{"testdata/overlay-tenancy.yaml"},
		SkipStorageCleaner: true,
	}
	s.e2eInitialize(t, "memory_tenancy")

	assertTenancyEnforced(t)
}

// TestTenancyWithRemoteStorage runs two processes with the tenants a and b: a
// jaeger binary whose storage is a gRPC backend, and a second jaeger binary
// that serves that storage through `remote_storage` from a memory store. A span
// is stored and returned only when the gRPC storage client of the first process
// sends the tenancy header and the second process accepts it.
func TestTenancyWithRemoteStorage(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageGRPC)
	if os.Getenv("SKIP_STARTING_BACKEND") == "true" {
		t.Skip("SKIP_STARTING_BACKEND is enabled, and this test starts a remote storage backend of its own with the tenants a and b")
	}

	remoteBackend := &E2EStorageIntegration{
		ConfigFile:         "../../config-remote-storage-backend.yaml",
		ConfigOverlays:     []string{"testdata/overlay-tenancy.yaml"},
		SkipStorageCleaner: true,
		HealthCheckPort:    12133,
		MetricsPort:        8887,
		EnvVarOverrides: map[string]string{
			"REMOTE_STORAGE_BACKEND_GRPC_ENDPOINT": "0.0.0.0:4316",
		},
	}
	remoteBackend.e2eInitialize(t, "grpc_tenancy_backend")

	collector := &E2EStorageIntegration{
		ConfigFile:         "../../config-remote-storage.yaml",
		ConfigOverlays:     []string{"testdata/overlay-tenancy.yaml"},
		SkipStorageCleaner: true,
	}
	collector.e2eInitialize(t, "grpc_tenancy")

	assertTenancyEnforced(t)
}

// assertTenancyEnforced asserts, through the OTLP receiver and the query API of
// a jaeger binary that runs with the tenants a and b, that a tenant reads only
// its own spans and that a request with no tenant, or with a tenant outside the
// tenant list, is rejected.
func assertTenancyEnforced(t *testing.T) {
	tenantA := newTenantClient(t, "a")
	tenantB := newTenantClient(t, "b")
	traceID := pcommon.TraceID{0xa}
	require.NoError(t, tenantA.writeTrace(traceID))

	assert.Equal(t, 1, tenantA.countSpans(t, traceID), "a tenant reads its own spans")
	assert.Zero(t, tenantB.countSpans(t, traceID), "a tenant does not read the spans of another tenant")

	rejectedTenants := []struct {
		name         string
		tenant       string
		expectedCode codes.Code
	}{
		{
			name:         "no tenancy header",
			tenant:       "",
			expectedCode: codes.Unauthenticated,
		},
		{
			name:         "tenant outside the tenant list",
			tenant:       "c",
			expectedCode: codes.PermissionDenied,
		},
	}
	for _, test := range rejectedTenants {
		t.Run(test.name, func(t *testing.T) {
			client := newTenantClient(t, test.tenant)

			_, err := client.reader.GetServices(context.Background())
			assert.Equal(t, test.expectedCode, status.Code(err), "query: %v", err)

			err = client.writeTrace(pcommon.TraceID{0xc})
			assert.Equal(t, test.expectedCode, status.Code(err), "export: %v", err)
		})
	}
}

func TestTenancyWithBatching(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageMemoryV2)

	s := &E2EStorageIntegration{
		ConfigFile: "../../config.yaml",
		ConfigOverlays: []string{
			"testdata/overlay-tenancy.yaml",
			"testdata/overlay-tenancy-batching.yaml",
		},
		SkipStorageCleaner: true,
	}
	s.e2eInitialize(t, "memory_tenancy_batching")

	tenantA := newTenantClient(t, "a")
	tenantB := newTenantClient(t, "b")
	const tracesPerTenant = 5
	var tracesOfA, tracesOfB []pcommon.TraceID
	for i := range tracesPerTenant {
		tracesOfA = append(tracesOfA, pcommon.TraceID{0xa, byte(i)})
		tracesOfB = append(tracesOfB, pcommon.TraceID{0xb, byte(i)})
	}
	// The two tenants send concurrently, so that requests of both reach the
	// queue of the exporter within one flush timeout. The test does not verify
	// that a batch held requests of both.
	writeErrors := make(chan error, 2)
	for _, sender := range []struct {
		client   tenantClient
		traceIDs []pcommon.TraceID
	}{
		{client: tenantA, traceIDs: tracesOfA},
		{client: tenantB, traceIDs: tracesOfB},
	} {
		go func() {
			var err error
			for _, traceID := range sender.traceIDs {
				err = errors.Join(err, sender.client.writeTrace(traceID))
			}
			writeErrors <- err
		}()
	}
	require.NoError(t, <-writeErrors)
	require.NoError(t, <-writeErrors)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, tracesPerTenant, tenantA.countSpans(c, tracesOfA...))
		assert.Equal(c, tracesPerTenant, tenantB.countSpans(c, tracesOfB...))
	}, 10*time.Second, 100*time.Millisecond, "each tenant reads its own spans")
	assert.Zero(t, tenantA.countSpans(t, tracesOfB...), "tenant a does not read the spans of tenant b")
	assert.Zero(t, tenantB.countSpans(t, tracesOfA...), "tenant b does not read the spans of tenant a")
}
