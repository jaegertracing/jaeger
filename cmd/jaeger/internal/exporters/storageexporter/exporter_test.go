// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package storageexporter

import (
	"context"
	"errors"
	"testing"

	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/storage/storagetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/client"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/consumer/consumererror"
	"go.opentelemetry.io/collector/exporter"
	"go.opentelemetry.io/collector/exporter/exporterhelper"
	"go.opentelemetry.io/collector/extension"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	noopmetric "go.opentelemetry.io/otel/metric/noop"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/cmd/internal/storageconfig"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerstorage"
	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/storage/v1"
	factorymocks "github.com/jaegertracing/jaeger/internal/storage/v1/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

type mockStorageExt struct {
	name           string
	factory        *tracestoremocks.Factory
	metricsFactory *factorymocks.MetricStoreFactory
	tenancyOptions tenancy.Options
}

func (m *mockStorageExt) TenancyOptions() tenancy.Options { return m.tenancyOptions }

var _ jaegerstorage.Extension = (*mockStorageExt)(nil)

func (*mockStorageExt) Start(context.Context, component.Host) error {
	panic("not implemented")
}

func (*mockStorageExt) Shutdown(context.Context) error {
	panic("not implemented")
}

func (m *mockStorageExt) TraceStorageFactory(name string) (tracestore.Factory, error) {
	if m.name == name {
		return m.factory, nil
	}
	return nil, errors.New("storage not found")
}

func (m *mockStorageExt) MetricStorageFactory(name string) (storage.MetricStoreFactory, error) {
	if m.name == name {
		return m.metricsFactory, nil
	}
	return nil, errors.New("metric storage not found")
}

func TestExporterConfigError(t *testing.T) {
	config := createDefaultConfig().(*Config)
	err := config.Validate()
	require.EqualError(t, err, "TraceStorage: non zero value required")
}

// fakeSyncFactory is a tracestore.Factory that also advertises a synchronous,
// byte-capped write mode via syncBulkWriteConfig. The embedded interface is nil;
// the batch-sizing guard never calls its factory methods, so tests that only
// exercise the guard don't need a working implementation.
type fakeSyncFactory struct {
	tracestore.Factory
	sync     bool
	maxBytes int
}

func (f fakeSyncFactory) SyncBulkWriteByteCap() (bool, int) { return f.sync, f.maxBytes }

// fakeFactoryExt is a jaegerstorage.Extension serving a single named trace-store
// factory, letting a start() test inject an arbitrary factory (e.g. fakeSyncFactory).
type fakeFactoryExt struct {
	name    string
	factory tracestore.Factory
}

func (*fakeFactoryExt) TenancyOptions() tenancy.Options { return tenancy.Options{} }

var _ jaegerstorage.Extension = (*fakeFactoryExt)(nil)

func (*fakeFactoryExt) Start(context.Context, component.Host) error { return nil }
func (*fakeFactoryExt) Shutdown(context.Context) error              { return nil }

func (e *fakeFactoryExt) TraceStorageFactory(name string) (tracestore.Factory, error) {
	if e.name == name {
		return e.factory, nil
	}
	return nil, errors.New("storage not found")
}

func (*fakeFactoryExt) MetricStorageFactory(string) (storage.MetricStoreFactory, error) {
	return nil, errors.New("metric storage not found")
}

func byteBatchQueue(maxSize int64) configoptional.Optional[exporterhelper.QueueBatchConfig] {
	return configoptional.Some(exporterhelper.QueueBatchConfig{
		Batch: configoptional.Some(exporterhelper.BatchConfig{
			Sizer:   exporterhelper.RequestSizerTypeBytes,
			MaxSize: maxSize,
		}),
	})
}

func TestWarnMisalignedSyncBatchSizing(t *testing.T) {
	const maxBytes = 5_000_000
	itemBatchQueue := configoptional.Some(exporterhelper.QueueBatchConfig{
		Batch: configoptional.Some(exporterhelper.BatchConfig{
			Sizer:   exporterhelper.RequestSizerTypeItems,
			MaxSize: maxBytes + 1,
		}),
	})
	tests := []struct {
		name     string
		factory  tracestore.Factory
		queue    configoptional.Optional[exporterhelper.QueueBatchConfig]
		wantWarn bool
	}{
		{name: "factory without sync capability is skipped", factory: new(tracestoremocks.Factory), queue: byteBatchQueue(maxBytes + 1)},
		{name: "async factory is skipped", factory: fakeSyncFactory{sync: false, maxBytes: maxBytes}, queue: byteBatchQueue(maxBytes + 1)},
		{name: "sync with zero cap is skipped", factory: fakeSyncFactory{sync: true, maxBytes: 0}, queue: byteBatchQueue(maxBytes + 1)},
		{name: "sync without queue is skipped", factory: fakeSyncFactory{sync: true, maxBytes: maxBytes}, queue: configoptional.None[exporterhelper.QueueBatchConfig]()},
		{name: "sync with queue but no batch is skipped", factory: fakeSyncFactory{sync: true, maxBytes: maxBytes}, queue: configoptional.Some(exporterhelper.QueueBatchConfig{})},
		{name: "sync with item-sized batch is skipped", factory: fakeSyncFactory{sync: true, maxBytes: maxBytes}, queue: itemBatchQueue},
		{name: "sync with byte batch at half the cap is quiet", factory: fakeSyncFactory{sync: true, maxBytes: maxBytes}, queue: byteBatchQueue(maxBytes / 2)},
		{name: "sync with byte batch over half the cap warns", factory: fakeSyncFactory{sync: true, maxBytes: maxBytes}, queue: byteBatchQueue(maxBytes/2 + 1), wantWarn: true},
		{name: "sync with byte batch over cap warns", factory: fakeSyncFactory{sync: true, maxBytes: maxBytes}, queue: byteBatchQueue(maxBytes + 1), wantWarn: true},
		{name: "sync with unbounded byte batch warns", factory: fakeSyncFactory{sync: true, maxBytes: maxBytes}, queue: byteBatchQueue(0), wantWarn: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			w := &TraceWriter{
				config: &Config{QueueConfig: tt.queue},
				logger: zap.New(core),
			}
			w.warnMisalignedSyncBatchSizing(tt.factory)
			if !tt.wantWarn {
				require.Zero(t, logs.Len())
				return
			}
			require.Equal(t, 1, logs.Len())
			require.Contains(t, logs.All()[0].Message, "not aligned with the storage's")
		})
	}
}

func TestExporterStartWarnsButSucceedsOnMisalignedSyncBatch(t *testing.T) {
	factory := new(tracestoremocks.Factory)
	factory.On("CreateTraceWriter").Return(nil, nil)

	core, logs := observer.New(zapcore.WarnLevel)
	host := storagetest.NewStorageHost()
	host.WithExtension(jaegerstorage.ID, &fakeFactoryExt{
		name:    "es",
		factory: fakeSyncFactory{Factory: factory, sync: true, maxBytes: 1000},
	})
	w := &TraceWriter{
		config: &Config{
			TraceStorage: "es",
			QueueConfig:  byteBatchQueue(2000),
		},
		logger: zap.New(core),
	}
	err := w.Start(context.Background(), host)
	require.NoError(t, err, "misaligned batch sizing must not fail startup")
	require.Equal(t, 1, logs.Len())
	require.Contains(t, logs.All()[0].Message, "not aligned with the storage's")
}

func TestExporterStartBadNameError(t *testing.T) {
	host := storagetest.NewStorageHost()
	host.WithExtension(jaegerstorage.ID, &mockStorageExt{name: "foo"})

	w := &TraceWriter{
		config: &Config{
			TraceStorage: "bar",
		},
	}
	err := w.Start(context.Background(), host)
	require.ErrorContains(t, err, "cannot find storage factory")
}

func TestExporterStartBadSpanstoreError(t *testing.T) {
	factory := new(tracestoremocks.Factory)
	factory.On("CreateTraceWriter").Return(nil, assert.AnError)

	host := storagetest.NewStorageHost()
	host.WithExtension(jaegerstorage.ID, &mockStorageExt{
		name:    "foo",
		factory: factory,
	})

	w := &TraceWriter{
		config: &Config{
			TraceStorage: "foo",
		},
	}
	err := w.Start(context.Background(), host)
	require.ErrorIs(t, err, assert.AnError)
}

func TestExporterStartWithoutStorageExtension(t *testing.T) {
	w := NewTraceWriter(directConfig(), componenttest.NewNopTelemetrySettings())
	err := w.Start(context.Background(), componenttest.NewNopHost())
	require.ErrorContains(t, err, "cannot find extension 'jaeger_storage'")
}

// Two jaeger_storage extensions have different multi_tenancy blocks, and each
// writer accepts the tenants of the extension that its storage_extension setting
// names.
func TestTraceWritersOfTwoStorageExtensions(t *testing.T) {
	idA := component.MustNewIDWithName("jaeger_storage", "a")
	idB := component.MustNewIDWithName("jaeger_storage", "b")
	host := storagetest.NewStorageHost()
	startStorageExtension := func(id component.ID, tenant string) {
		ext, err := jaegerstorage.NewFactory().Create(
			context.Background(),
			extension.Settings{
				ID: id,
				TelemetrySettings: component.TelemetrySettings{
					Logger:         zaptest.NewLogger(t),
					TracerProvider: nooptrace.NewTracerProvider(),
					MeterProvider:  noopmetric.NewMeterProvider(),
				},
			},
			&jaegerstorage.Config{
				Config: storageconfig.Config{
					TraceBackends: map[string]storageconfig.TraceBackend{
						"memory": {Memory: &memory.Configuration{MaxTraces: 10000}},
					},
				},
				Tenancy: tenancy.Options{
					Enabled: true,
					Tenants: []string{tenant},
				},
			},
		)
		require.NoError(t, err)
		host.WithExtension(id, ext)
		require.NoError(t, ext.Start(context.Background(), host))
		t.Cleanup(func() { require.NoError(t, ext.Shutdown(context.Background())) })
	}
	startStorageExtension(idA, "tenant-a")
	startStorageExtension(idB, "tenant-b")

	newWriter := func(storageID component.ID) *TraceWriter {
		cfg := &Config{
			TraceStorage:       "memory",
			StorageExtensionID: storageID,
		}
		return NewTraceWriter(cfg, componenttest.NewNopTelemetrySettings())
	}
	writeAs := func(w *TraceWriter, tenant string) error {
		traces := ptrace.NewTraces()
		traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		return w.WriteTraces(contextWithClientMetadata("x-tenant", tenant), traces)
	}

	writerA := newWriter(idA)
	require.NoError(t, writerA.Start(context.Background(), host))
	require.NoError(t, writeAs(writerA, "tenant-a"))
	require.ErrorContains(t, writeAs(writerA, "tenant-b"), "unknown tenant")

	writerB := newWriter(idB)
	require.NoError(t, writerB.Start(context.Background(), host))
	require.NoError(t, writeAs(writerB, "tenant-b"))
	require.ErrorContains(t, writeAs(writerB, "tenant-a"), "unknown tenant")

	err := newWriter(component.ID{}).Start(context.Background(), host)
	require.ErrorContains(t, err, "set storage_extension on each component that uses storage")
}

type contextRecordingWriter struct {
	contexts []context.Context
}

func (w *contextRecordingWriter) WriteTraces(ctx context.Context, _ ptrace.Traces) error {
	w.contexts = append(w.contexts, ctx)
	return nil
}

func startTraceWriter(t *testing.T, storageWriter tracestore.Writer, tenancyOptions tenancy.Options) *TraceWriter {
	cfg := directConfig()
	w := NewTraceWriter(cfg, componenttest.NewNopTelemetrySettings())
	host := hostWith(cfg.TraceStorage, writerFactory(storageWriter), tenancyOptions)
	require.NoError(t, w.Start(context.Background(), host))
	return w
}

func contextWithClientMetadata(header, value string) context.Context {
	return client.NewContext(context.Background(), client.Info{
		Metadata: client.NewMetadata(map[string][]string{header: {value}}),
	})
}

func TestWriteTracesSetsTenant(t *testing.T) {
	tenancyOptions := tenancy.Options{
		Enabled: true,
		Tenants: []string{"a", "b"},
	}
	tests := []struct {
		name           string
		ctx            context.Context
		expectedTenant string
		expectedError  string
	}{
		{
			name:           "tenant in the client metadata",
			ctx:            contextWithClientMetadata("x-tenant", "a"),
			expectedTenant: "a",
		},
		{
			name:           "tenant in the metadata of an incoming gRPC call",
			ctx:            metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-tenant", "b")),
			expectedTenant: "b",
		},
		{
			name:           "tenant already in the context",
			ctx:            tenancy.WithTenant(context.Background(), "a"),
			expectedTenant: "a",
		},
		{
			name: "no tenancy header",
			ctx:  context.Background(),
			expectedError: "Permanent error: rpc error: code = PermissionDenied desc = missing tenant header: " +
				`no "x-tenant" header in the request context; if the sender set it, ` +
				"set include_metadata on each receiver and add the header to metadata_keys of each batching stage",
		},
		{
			name:          "tenant outside the tenant list",
			ctx:           contextWithClientMetadata("x-tenant", "c"),
			expectedError: "Permanent error: rpc error: code = PermissionDenied desc = unknown tenant",
		},
		{
			name: "duplicated tenancy header",
			ctx: client.NewContext(context.Background(), client.Info{
				Metadata: client.NewMetadata(map[string][]string{"x-tenant": {"a", "b"}}),
			}),
			expectedError: "Permanent error: rpc error: code = PermissionDenied desc = extra tenant header",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := &contextRecordingWriter{}
			w := startTraceWriter(t, recorder, tenancyOptions)

			err := w.WriteTraces(test.ctx, ptrace.NewTraces())

			if test.expectedError != "" {
				require.EqualError(t, err, test.expectedError)
				assert.True(t, consumererror.IsPermanent(err))
				assert.Equal(t, codes.PermissionDenied, status.Code(err), "the tenancy error stays the cause")
				assert.Empty(t, recorder.contexts, "a rejected batch is not written")
				return
			}
			require.NoError(t, err)
			require.Len(t, recorder.contexts, 1)
			assert.Equal(t, test.expectedTenant, tenancy.GetTenant(recorder.contexts[0]))
		})
	}
}

func TestWriteTracesWithoutTenancyKeepsContext(t *testing.T) {
	recorder := &contextRecordingWriter{}
	w := startTraceWriter(t, recorder, tenancy.Options{})
	ctx := contextWithClientMetadata("x-tenant", "a")

	require.NoError(t, w.WriteTraces(ctx, ptrace.NewTraces()))

	require.Len(t, recorder.contexts, 1)
	assert.Equal(t, ctx, recorder.contexts[0])
}

func TestExporter(t *testing.T) {
	exporterFactory := NewFactory()

	ctx := context.Background()
	telemetrySettings := component.TelemetrySettings{
		Logger:         zaptest.NewLogger(t),
		TracerProvider: nooptrace.NewTracerProvider(),
		MeterProvider:  noopmetric.NewMeterProvider(),
	}

	const memstoreName = "memstore"
	config := &Config{
		TraceStorage: memstoreName,
	}
	err := config.Validate()
	require.NoError(t, err)

	tracesExporter, err := exporterFactory.CreateTraces(ctx, exporter.Settings{
		ID:                ID,
		TelemetrySettings: telemetrySettings,
		BuildInfo:         component.NewDefaultBuildInfo(),
	}, config)
	require.NoError(t, err)

	host := makeStorageExtension(t, memstoreName)

	require.NoError(t, tracesExporter.Start(ctx, host))
	defer func() {
		require.NoError(t, tracesExporter.Shutdown(ctx))
	}()

	traces := ptrace.NewTraces()
	rSpans := traces.ResourceSpans().AppendEmpty()
	sSpans := rSpans.ScopeSpans().AppendEmpty()
	span := sSpans.Spans().AppendEmpty()

	spanID := pcommon.NewSpanIDEmpty()
	spanID[5] = 5 // 0000000000050000
	span.SetSpanID(spanID)

	traceID := pcommon.NewTraceIDEmpty()
	traceID[15] = 1 // 00000000000000000000000000000001
	span.SetTraceID(traceID)

	err = tracesExporter.ConsumeTraces(ctx, traces)
	require.NoError(t, err)

	storageExt, err := jaegerstorage.GetExtension(component.ID{}, host)
	require.NoError(t, err)
	storageFactory, err := storageExt.TraceStorageFactory(memstoreName)
	require.NoError(t, err)
	traceReader, err := storageFactory.CreateTraceReader()
	require.NoError(t, err)
	requiredTraceID := [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	getTracesIter := traceReader.GetTraces(ctx, tracestore.GetTraceParams{
		TraceID: requiredTraceID,
	})
	requiredTrace, err := jiter.FlattenWithErrors(getTracesIter)
	require.NoError(t, err)
	resource := requiredTrace[0].ResourceSpans().At(0)
	assert.Equal(t, spanID, resource.ScopeSpans().At(0).Spans().At(0).SpanID())

	// check that the service name attribute was added by the sanitizer
	serviceName, ok := resource.Resource().Attributes().Get(string(otelsemconv.ServiceNameKey))
	require.True(t, ok)
	require.Equal(t, "missing-service-name", serviceName.Str())
}

func makeStorageExtension(t *testing.T, memstoreName string) component.Host {
	telemetrySettings := component.TelemetrySettings{
		Logger:         zaptest.NewLogger(t),
		TracerProvider: nooptrace.NewTracerProvider(),
		MeterProvider:  noopmetric.NewMeterProvider(),
	}
	extensionFactory := jaegerstorage.NewFactory()
	storageExtension, err := extensionFactory.Create(
		context.Background(),
		extension.Settings{
			ID:                jaegerstorage.ID,
			TelemetrySettings: telemetrySettings,
		},
		&jaegerstorage.Config{
			Config: storageconfig.Config{
				TraceBackends: map[string]storageconfig.TraceBackend{
					memstoreName: {Memory: &memory.Configuration{MaxTraces: 10000}},
				},
			},
		},
	)
	require.NoError(t, err)

	host := storagetest.NewStorageHost()
	host.WithExtension(jaegerstorage.ID, storageExtension)

	err = storageExtension.Start(context.Background(), host)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storageExtension.Shutdown(context.Background())) })

	return host
}

// Tests that the exporter doesn't panic when
// processing read-only trace data (which happens when there are multiple exporters)
func TestExporterWithReadOnlyTraces(t *testing.T) {
	exporterFactory := NewFactory()

	ctx := context.Background()
	telemetrySettings := component.TelemetrySettings{
		Logger:         zaptest.NewLogger(t),
		TracerProvider: nooptrace.NewTracerProvider(),
		MeterProvider:  noopmetric.NewMeterProvider(),
	}

	const memstoreName = "memstore"
	config := &Config{
		TraceStorage: memstoreName,
	}
	err := config.Validate()
	require.NoError(t, err)

	tracesExporter, err := exporterFactory.CreateTraces(ctx, exporter.Settings{
		ID:                ID,
		TelemetrySettings: telemetrySettings,
		BuildInfo:         component.NewDefaultBuildInfo(),
	}, config)
	require.NoError(t, err)

	host := makeStorageExtension(t, memstoreName)

	require.NoError(t, tracesExporter.Start(ctx, host))
	defer func() {
		require.NoError(t, tracesExporter.Shutdown(ctx))
	}()

	traces := ptrace.NewTraces()
	rSpans := traces.ResourceSpans().AppendEmpty()
	sSpans := rSpans.ScopeSpans().AppendEmpty()
	span := sSpans.Spans().AppendEmpty()

	spanID := pcommon.NewSpanIDEmpty()
	spanID[5] = 5 // 0000000000050000
	span.SetSpanID(spanID)

	traceID := pcommon.NewTraceIDEmpty()
	traceID[15] = 1 // 00000000000000000000000000000001
	span.SetTraceID(traceID)

	// Mark traces as read-only to simulate the multiple exporters scenario
	// This is what causes the panic in the original issue
	traces.MarkReadOnly()

	// This should not panic even though traces are read-only
	err = tracesExporter.ConsumeTraces(ctx, traces)
	require.NoError(t, err)

	storageExt, err := jaegerstorage.GetExtension(component.ID{}, host)
	require.NoError(t, err)
	storageFactory, err := storageExt.TraceStorageFactory(memstoreName)
	require.NoError(t, err)
	traceReader, err := storageFactory.CreateTraceReader()
	require.NoError(t, err)
	requiredTraceID := [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	getTracesIter := traceReader.GetTraces(ctx, tracestore.GetTraceParams{
		TraceID: requiredTraceID,
	})
	requiredTrace, err := jiter.FlattenWithErrors(getTracesIter)
	require.NoError(t, err)
	resource := requiredTrace[0].ResourceSpans().At(0)
	assert.Equal(t, spanID, resource.ScopeSpans().At(0).Spans().At(0).SpanID())

	serviceName, ok := resource.Resource().Attributes().Get(string(otelsemconv.ServiceNameKey))
	require.True(t, ok)
	require.Equal(t, "missing-service-name", serviceName.Str())
}
