// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"context"
	"io"
	"strings"

	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/extension/extensionauth"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/metrics"
	escfg "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/tracestoremetrics"
	v2depstore "github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/depstore"
	v2tracestore "github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

const tagError = "error"

var (
	_ io.Closer                      = (*Factory)(nil)
	_ tracestore.Factory             = (*Factory)(nil)
	_ tracestore.SyncBulkWriteConfig = (*Factory)(nil)
	_ depstore.Factory               = (*Factory)(nil)
	// Adaptive sampling needs both CreateSamplingStore and CreateLock. Asserting
	// the interface here keeps the Elasticsearch factory from silently losing
	// either method.
	_ storage.SamplingStoreFactory = (*Factory)(nil)
)

type Factory struct {
	// FactoryBase is embedded rather than held in a named field so that the
	// methods it already provides — Close, Purge, CreateSamplingStore — reach
	// callers directly instead of through pass-throughs. Factory's own config and
	// metricsFactory shadow the embedded ones, as they did before.
	*FactoryBase
	config         escfg.Configuration
	metricsFactory metrics.Factory
}

func NewFactory(ctx context.Context, cfg escfg.Configuration, telset telemetry.Settings, httpAuth extensionauth.HTTPClient) (*Factory, error) {
	// Ensure required fields are always included in tagsAsFields
	cfg = ensureRequiredFields(cfg)

	base, err := NewFactoryBase(ctx, cfg, telset.Metrics, telset.Logger, telset.TracerProvider, httpAuth)
	if err != nil {
		return nil, err
	}
	f := &Factory{
		FactoryBase:    base,
		config:         cfg,
		metricsFactory: telset.Metrics,
	}
	return f, nil
}

func (f *Factory) CreateTraceReader() (tracestore.Reader, error) {
	params := f.GetSpanReaderParams()
	reader := v2tracestore.NewTraceReader(params)
	return tracestoremetrics.NewReaderDecorator(reader, f.metricsFactory), nil
}

func (f *Factory) CreateTraceWriter() (tracestore.Writer, error) {
	params := f.GetSpanWriterParams()
	wr := v2tracestore.NewTraceWriter(params)
	return wr, nil
}

// SyncBulkWriteByteCap implements tracestore.SyncBulkWriteConfig: it reports
// whether spans are written synchronously (write_mode: sync) and, if so, the
// maximum number of bytes the synchronous writer places in a single _bulk request
// (bulk_processing.max_bytes). A blocking exporter uses it to check its configured
// batch size against the cap (RFC 0007 §4.5). In async mode sync is false and the
// cap is irrelevant.
func (f *Factory) SyncBulkWriteByteCap() (sync bool, maxBytes int) {
	return f.config.EffectiveWriteMode() == escfg.WriteModeSync, f.config.BulkProcessing.MaxBytes
}

func (f *Factory) CreateDependencyReader() (depstore.Reader, error) {
	params := f.GetDependencyStoreParams()
	return v2depstore.NewDependencyStoreV2(params), nil
}

// ensureRequiredFields adds span.kind and span.status error to tags-as-fields configuration
// regardless of user settings. It writes the result back to the spelling in use, so that
// the deprecated top-level one stays set and NewFactoryBase still warns about it; every
// reader goes through ResolvedTagsAsFields and sees the same value either way.
func ensureRequiredFields(cfg escfg.Configuration) escfg.Configuration {
	tags := cfg.ResolvedTagsAsFields()
	if !tags.AllAsFields {
		if tags.Include != "" && !strings.HasSuffix(tags.Include, ",") {
			tags.Include += ","
		}
		tags.Include += model.SpanKindKey + "," + tagError
	}
	if cfg.Tags.HasValue() {
		cfg.Tags = configoptional.Some(tags)
	} else {
		cfg.Indices.Spans.Tags = tags
	}
	return cfg
}
