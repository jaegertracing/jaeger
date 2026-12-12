// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"context"
	"errors"
	"fmt"
	"io"

	"go.opentelemetry.io/collector/extension/extensionauth"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/distributedlock"
	"github.com/jaegertracing/jaeger/internal/hostname"
	"github.com/jaegertracing/jaeger/internal/metrics"
	eslock "github.com/jaegertracing/jaeger/internal/storage/distributedlock/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/indices"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore"
	essamplestore "github.com/jaegertracing/jaeger/internal/storage/v1/elasticsearch/samplingstore"
	esdepstorev2 "github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/depstore"
	esspanstore "github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core"
)

var _ io.Closer = (*FactoryBase)(nil)

// FactoryBase for Elasticsearch backend.
type FactoryBase struct {
	metricsFactory metrics.Factory
	logger         *zap.Logger
	tracer         trace.TracerProvider

	// newESClientFn constructs the shared esclient over the transport pool that
	// backs every data-plane path. Tests override it to inject a client that
	// doesn't probe a live cluster (esclient.NewClient issues a GET / at construction).
	newESClientFn func(ctx context.Context, c *config.Configuration, logger *zap.Logger, httpAuth extensionauth.HTTPClient) (*esclient.Client, error)
	// newBulkIndexerFn constructs the bulk writer over the esclient. Tests override
	// it, like the client constructor above, to inject a failing indexer and
	// exercise the construction error path.
	newBulkIndexerFn func(client *esclient.Client, cfg esclient.BulkIndexerConfig, mf metrics.Factory, logger *zap.Logger) (*esclient.BulkIndexer, error)

	config *config.Configuration

	// esClient is the shared esclient over the transport pool that backs every
	// data-plane path; searcher and asyncBulkWriter compose over it, and the admin
	// operations (templates, purge) run an IndicesClient over it too.
	esClient *esclient.Client
	// searcher and asyncBulkWriter are the data-plane surfaces over the esclient
	// transport pool: service/operation reads, span writes, sampling reads/writes,
	// dependency and metric reads. The factory owns the async bulk indexer's
	// lifecycle and closes it in Close.
	searcher        esclient.Searcher
	asyncBulkWriter *esclient.BulkIndexer
	// serviceOperations holds the service:operation dedup cache every span writer
	// this factory creates shares. The factory owns it so that Purge can clear it:
	// deleting the indices without clearing the cache would leave the writers
	// suppressing the service documents that the emptied indices need back.
	serviceOperations *esspanstore.ServiceOperationStorage

	tags []string
}

// factoryOption overrides a factory field before construction proceeds. It lets
// tests inject failing/fake client constructors through the newESClientFn /
// newBulkIndexerFn fields to exercise the construction error paths.
type factoryOption func(*FactoryBase)

func NewFactoryBase(
	ctx context.Context,
	cfg config.Configuration,
	metricsFactory metrics.Factory,
	logger *zap.Logger,
	tracerProvider trace.TracerProvider,
	httpAuth extensionauth.HTTPClient,
	opts ...factoryOption,
) (*FactoryBase, error) {
	f := &FactoryBase{
		config:           &cfg,
		newESClientFn:    esclient.NewClient,
		newBulkIndexerFn: esclient.NewBulkIndexer,
		tracer:           tracerProvider,
	}
	for _, opt := range opts {
		opt(f)
	}
	// If construction fails partway, close whatever was already created (the
	// esclient and the bulk indexer's workers). Close is nil-safe.
	success := false
	defer func() { //nolint:contextcheck // Close releases resources and takes no context
		if !success {
			_ = f.Close()
		}
	}()
	f.metricsFactory = metricsFactory
	f.logger = logger
	f.config.LogDeprecationWarnings(logger)
	tags, err := f.config.TagKeysAsFields()
	if err != nil {
		return nil, err
	}
	f.tags = tags

	// One esclient over the transport pool backs every path — the searcher, the
	// bulk indexer, and the admin IndicesClient (templates, purge) — with a single
	// version probe.
	esClient, err := f.newESClientFn(ctx, f.config, logger, httpAuth)
	if err != nil {
		return nil, fmt.Errorf("failed to create Elasticsearch data client: %w", err)
	}
	f.esClient = esClient
	f.searcher = esclient.SearchClient{Client: esClient}
	// esutil.BulkIndexer flushes on a byte threshold or a time interval only; it
	// has no action-count trigger, so BulkProcessing.MaxActions is not wired here.
	asyncBulkWriter, err := f.newBulkIndexerFn(esClient, esclient.BulkIndexerConfig{
		FlushBytes:    f.config.BulkProcessing.MaxBytes,
		FlushInterval: f.config.BulkProcessing.FlushInterval,
		Workers:       f.config.BulkProcessing.Workers,
	}, metricsFactory, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create Elasticsearch bulk indexer: %w", err)
	}
	f.asyncBulkWriter = asyncBulkWriter
	// Write-only: the span writer builds service documents but never reads them back.
	f.serviceOperations = esspanstore.NewServiceOperationStorage(nil, logger, f.config.ServiceCacheTTL)

	err = f.createTemplates(ctx)
	if err != nil {
		return nil, err
	}

	success = true
	return f, nil
}

// GetSpanReaderParams returns the SpanReaderParams which can be used to initialize the v1 and v2 readers.
func (f *FactoryBase) GetSpanReaderParams() esspanstore.SpanReaderParams {
	spanRotation, serviceRotation := f.buildRotations()
	spanRC := f.config.ResolvedSpanRotation()
	maxSpanAge := f.config.MaxSpanAge
	// See timeRangeDesign comment in reader.go.
	// For alias-based rotation, ReadTargets ignores the time range (always returns
	// the alias), so max_span_age is irrelevant for index selection. We override it
	// to DawnOfTimeSpanAge so the time-range filter in the ES query doesn't exclude
	// old traces.
	if !spanRC.Periodic.HasValue() {
		maxSpanAge = esspanstore.DawnOfTimeSpanAge
	}
	return esspanstore.SpanReaderParams{
		Searcher:               f.searcher,
		NumericAttributes:      f.config.Indices.Spans.NumericAttributes,
		MaxDocCount:            f.config.MaxDocCount,
		SpanSearchTieBreakByID: f.config.SpanSearchTieBreakByID,
		MaxSpanAge:             maxSpanAge,
		ServicesMaxLookback:    f.config.MaxSpanAge,
		MaxTraceDuration:       f.config.MaxTraceDuration,
		TagDotReplacement:      f.config.ResolvedTagsAsFields().DotReplacement,
		Logger:                 f.logger,
		Tracer:                 f.tracer.Tracer("esspanstore.SpanReader"),
		SpanRotation:           spanRotation,
		ServiceRotation:        serviceRotation,
	}
}

// spanBatchWriter chooses the batch writer the span writer uses, from
// elasticsearch.write_mode: the synchronous writer (one blocking _bulk per batch,
// returning the real error — RFC 0007) or the default asynchronous indexer.
// max_bytes is reused as the sync chunk cap. The async indexer is created regardless
// because the dependency and sampling paths use it in every mode (RFC 0007 scopes
// write_mode to spans — see the RFC's open question on those paths); the sync writer
// holds no resources of its own (it writes over esClient, which the factory closes).
func (f *FactoryBase) spanBatchWriter() esclient.BatchWriter {
	if f.config.EffectiveWriteMode() == config.WriteModeSync {
		return esclient.NewSyncBulkWriter(f.esClient, f.config.BulkProcessing.MaxBytes, f.config.EffectivePoisonHandling() == config.PoisonDrop, f.metricsFactory, f.logger)
	}
	return f.asyncBulkWriter
}

// GetSpanWriterParams returns the SpanWriterParams which can be used to initialize the v1 and v2 writers.
func (f *FactoryBase) GetSpanWriterParams() esspanstore.SpanWriterParams {
	spanRotation, serviceRotation := f.buildRotations()
	tags := f.config.ResolvedTagsAsFields()
	return esspanstore.SpanWriterParams{
		BatchWriter:       f.spanBatchWriter(),
		AllTagsAsFields:   tags.AllAsFields,
		TagKeysAsFields:   f.tags,
		TagDotReplacement: tags.DotReplacement,
		Logger:            f.logger,
		MetricsFactory:    f.metricsFactory,
		ServiceOperations: f.serviceOperations,
		SpanRotation:      spanRotation,
		ServiceRotation:   serviceRotation,
	}
}

// GetDependencyStoreParams returns the esdepstorev2.Params which can be used to initialize the v1 and v2 dependency stores.
func (f *FactoryBase) GetDependencyStoreParams() esdepstorev2.Params {
	return esdepstorev2.Params{
		Searcher:    f.searcher,
		BatchWriter: f.asyncBulkWriter,
		Logger:      f.logger,
		MaxDocCount: f.config.MaxDocCount,
		Rotation:    f.buildDependencyRotation(),
	}
}

func (f *FactoryBase) CreateSamplingStore(int /* maxBuckets */) (samplingstore.Store, error) {
	params := essamplestore.Params{
		Searcher:    f.searcher,
		BatchWriter: f.asyncBulkWriter,
		Logger:      f.logger,
		Lookback:    f.config.AdaptiveSamplingLookback,
		MaxDocCount: f.config.MaxDocCount,
		Rotation:    f.buildSamplingRotation(),
	}
	store := essamplestore.NewSamplingStore(params)

	if f.config.CreateIndexTemplates {
		templateName := f.config.Indices.IndexPrefix.Apply(config.SamplingIndexName)
		if err := f.indicesClient().CreateTemplate(context.Background(), templateName, esclient.SamplingMapping); err != nil {
			return nil, fmt.Errorf("failed to create template: %w", err)
		}
	}

	return store, nil
}

// CreateLock implements storage.SamplingStoreFactory. The lock is backed by lease
// documents in the cluster that holds the rest of the sampling data, so adaptive
// sampling needs no second backend to elect a leader.
func (f *FactoryBase) CreateLock() (distributedlock.Lock, error) {
	owner, err := hostname.AsIdentifier()
	if err != nil {
		return nil, fmt.Errorf("failed to determine the lock owner identifier: %w", err)
	}
	index := f.config.Indices.IndexPrefix.Apply(config.LeasesIndexName)
	f.logger.Info(
		"Using Elasticsearch leases index for the distributed lock",
		zap.String("index", index),
		zap.String("participantName", owner),
	)
	return eslock.NewLock(f.esClient, index, owner, f.config.QueryTimeout), nil
}

// indicesClient builds the esclient admin client used to install index
// templates, carrying the resolved index and ILM config the renderer needs.
// The client renders each template body from its own resolved backend version,
// so the factory no longer reads GetVersion here.
func (f *FactoryBase) indicesClient() *esclient.IndicesClient {
	spanRC := f.config.ResolvedSpanRotation()
	var ilmPolicyName string
	if spanRC.AutoRollover.HasValue() {
		ilmPolicyName = spanRC.AutoRollover.Get().PolicyName
	}
	return &esclient.IndicesClient{
		Client:  f.esClient,
		Indices: f.config.Indices,
		// Purge deletes "*" for cleanup, so tolerate missing indices rather than
		// failing when there is nothing to delete.
		IgnoreUnavailableIndex: true,
		UseILM:                 ilmPolicyName != "",
		ILMPolicyName:          ilmPolicyName,
	}
}

// Close closes the resources held by the factory. The bulk indexer is closed
// here (flushing buffered writes and stopping its workers) even when no writer
// was created, e.g. a query-only service.
func (f *FactoryBase) Close() error {
	var errs []error
	if f.asyncBulkWriter != nil {
		errs = append(errs, f.asyncBulkWriter.Close())
	}
	// Release the owned esclient's pooled idle connections. The data plane
	// (searcher, bulk indexer, admin ops) runs over this client. Close is safe on
	// a nil Client.
	errs = append(errs, f.esClient.Close())
	return errors.Join(errs...)
}

// Purge resets the storage to empty: it deletes the indices and clears the span
// writers' service:operation cache, which is part of that state. A cache entry left
// behind suppresses the service document for the next write, so the emptied index
// would not get it back until the entry expired (12 hours by default).
func (f *FactoryBase) Purge(ctx context.Context) error {
	err := f.indicesClient().DeleteAllIndices(ctx)
	f.serviceOperations.ClearCache()
	return err
}

// buildSamplingRotation builds the rotation for the adaptive sampling indices.
// It is deliberately local, writes included: this rotation serves GetThroughput,
// whose search shares one MaxDocCount budget across every read target, so a
// federated rotation would spread that budget over clusters and fold foreign
// rates into the snapshot the leader saves locally.
func (f *FactoryBase) buildSamplingRotation() indices.Rotation {
	return indices.BuildRotation(
		f.config.Indices.IndexPrefix,
		config.SamplingIndexName,
		f.config.ResolvedSamplingRotation(),
		nil,
		f.logger,
	)
}

func (f *FactoryBase) buildDependencyRotation() indices.Rotation {
	return indices.BuildRotation(
		f.config.Indices.IndexPrefix,
		config.DependencyIndexName,
		f.config.ResolvedDependencyRotation(),
		f.config.RemoteReadClusters,
		f.logger,
	)
}

func (f *FactoryBase) buildRotations() (spanRotation, serviceRotation indices.Rotation) {
	prefix := f.config.Indices.IndexPrefix
	spanRotation = indices.BuildRotation(
		prefix,
		config.SpanIndexName,
		f.config.ResolvedSpanRotation(),
		f.config.RemoteReadClusters,
		f.logger,
	)
	serviceRotation = indices.BuildRotation(
		prefix,
		config.ServiceIndexName,
		f.config.ResolvedServiceRotation(),
		f.config.RemoteReadClusters,
		f.logger,
	)
	return spanRotation, serviceRotation
}

func (f *FactoryBase) createTemplates(ctx context.Context) error {
	if !f.config.CreateIndexTemplates {
		return nil
	}
	ic := f.indicesClient()
	jaegerSpanIdx := f.config.Indices.IndexPrefix.Apply(config.SpanIndexName)
	jaegerServiceIdx := f.config.Indices.IndexPrefix.Apply(config.ServiceIndexName)
	if err := ic.CreateTemplate(ctx, jaegerSpanIdx, esclient.SpanMapping); err != nil {
		return fmt.Errorf("failed to create template %q: %w", jaegerSpanIdx, err)
	}
	if err := ic.CreateTemplate(ctx, jaegerServiceIdx, esclient.ServiceMapping); err != nil {
		return fmt.Errorf("failed to create template %q: %w", jaegerServiceIdx, err)
	}
	return nil
}
