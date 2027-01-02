// Copyright (c) 2023 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerstorage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/extension"
	"go.opentelemetry.io/collector/extension/extensionauth"

	"github.com/jaegertracing/jaeger/cmd/internal/storageconfig"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/metrics/otelmetrics"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	esmetrics "github.com/jaegertracing/jaeger/internal/storage/metricstore/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/metricstore/prometheus"
	"github.com/jaegertracing/jaeger/internal/storage/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

var _ Extension = (*storageExt)(nil)

type Extension interface {
	extension.Extension
	TraceStorageFactory(name string) (tracestore.Factory, error)
	MetricStorageFactory(name string) (storage.MetricStoreFactory, error)
	// TenancyOptions returns the multi_tenancy block of the extension.
	TenancyOptions() tenancy.Options
}

type storageExt struct {
	// id is the ID under which the configuration declares this extension. A
	// process can have several jaeger_storage extensions, so an error that
	// names the extension prints the ID and not the type.
	id               component.ID
	config           *Config
	telset           telemetry.Settings
	factories        map[string]tracestore.Factory
	metricsFactories map[string]storage.MetricStoreFactory
	factoryMu        sync.Mutex
}

func (s *storageExt) TenancyOptions() tenancy.Options {
	return s.config.Tenancy
}

// GetExtension returns the jaeger_storage extension with the given ID, which a
// component takes from its storage_extension setting, such as jaeger_storage/a.
// A zero id selects the only jaeger_storage extension of the process, and is
// an error when the process has several. A component therefore needs the
// setting when the configuration declares several jaeger_storage extensions,
// and a component that is an extension needs it also when the only
// jaeger_storage extension has a name (see DependencyID).
func GetExtension(id component.ID, host component.Host) (Extension, error) {
	var comp component.Component
	if id == (component.ID{}) {
		for extID, ext := range host.GetExtensions() {
			if extID.Type() != componentType {
				continue
			}
			if comp != nil {
				return nil, fmt.Errorf(
					"multiple '%s' extensions are configured; set storage_extension on each component that uses storage, "+
						"or declare all backends in one extension",
					componentType,
				)
			}
			id, comp = extID, ext
		}
		if comp == nil {
			return nil, fmt.Errorf(
				"cannot find extension '%s' (make sure it's defined earlier in the config)",
				componentType,
			)
		}
	} else {
		if id.Type() != componentType {
			return nil, fmt.Errorf("extension '%s' named by storage_extension is not a %s extension", id, componentType)
		}
		var found bool
		if comp, found = host.GetExtensions()[id]; !found {
			return nil, fmt.Errorf(
				"cannot find extension '%s' named by storage_extension (make sure it's defined in the config)",
				id,
			)
		}
	}
	ext, ok := comp.(Extension)
	if !ok {
		return nil, fmt.Errorf("extension '%s' is not of expected type '%s'", id, componentType)
	}
	return ext, nil
}

// DependencyID returns the ID that an extension reports from its Dependencies
// method for its storage_extension setting, so that the collector starts the
// jaeger_storage extension first. Without the setting the ID is the bare
// jaeger_storage, and the collector rejects a configuration that has no
// extension with that ID, so an extension needs the setting when every
// jaeger_storage extension has a name.
func DependencyID(id component.ID) component.ID {
	if id == (component.ID{}) {
		return ID
	}
	return id
}

func newStorageExt(id component.ID, cfg *Config, telset component.TelemetrySettings) *storageExt {
	// Initialize telemetry.Settings with host=nil, will be set in Start()
	tset := telemetry.Settings{
		Logger:         telset.Logger,
		MeterProvider:  telset.MeterProvider,
		TracerProvider: telset.TracerProvider,
	}
	return &storageExt{
		id:               id,
		config:           cfg,
		telset:           tset,
		factories:        make(map[string]tracestore.Factory),
		metricsFactories: make(map[string]storage.MetricStoreFactory),
	}
}

func (s *storageExt) Start(_ context.Context, host component.Host) error {
	// Set host in telset for use in lazy factory initialization
	s.telset.Host = host
	s.telset.Metrics = otelmetrics.NewFactory(s.telset.MeterProvider).Namespace(metrics.NSOptions{Name: "jaeger"})

	// Validate configurations early to catch errors at startup
	for name, cfg := range s.config.TraceBackends {
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("invalid configuration for trace storage '%s': %w", name, err)
		}
	}
	for name, cfg := range s.config.MetricBackends {
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("invalid configuration for metric storage '%s': %w", name, err)
		}
	}

	return nil
}

func (s *storageExt) Shutdown(context.Context) error {
	var errs []error
	for _, factory := range s.factories {
		if closer, ok := factory.(io.Closer); ok {
			err := closer.Close()
			if err != nil {
				errs = append(errs, err)
			}
		}
	}
	for _, metricfactory := range s.metricsFactories {
		if closer, ok := metricfactory.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (s *storageExt) TraceStorageFactory(name string) (tracestore.Factory, error) {
	s.factoryMu.Lock()
	defer s.factoryMu.Unlock()

	// Return cached factory if already created
	if f, ok := s.factories[name]; ok {
		return f, nil
	}

	// Check if configuration exists
	cfg, ok := s.config.TraceBackends[name]
	if !ok {
		return nil, fmt.Errorf(
			"storage '%s' not declared in '%s' extension configuration",
			name, s.id,
		)
	}

	// Create factory on demand
	factory, err := storageconfig.CreateTraceStorageFactory(
		context.Background(),
		name,
		cfg,
		s.telset,
		func(authCfg config.Authentication, backendType, backendName string) (extensionauth.HTTPClient, error) {
			return s.resolveAuthenticator(s.telset.Host, authCfg, backendType, backendName)
		},
		s.config.Tenancy,
	)
	if err != nil {
		return nil, fmt.Errorf("'%s' extension: %w", s.id, err)
	}

	s.factories[name] = factory
	return factory, nil
}

// createMetricStorageFactory is a helper function to create a metric storage factory
func (s *storageExt) createMetricStorageFactory(name string, cfg storageconfig.MetricBackend, telset telemetry.Settings) (storage.MetricStoreFactory, error) {
	scopedMetricsFactory := func(name, kind, role string) metrics.Factory {
		return telset.Metrics.Namespace(metrics.NSOptions{
			Name: "storage",
			Tags: map[string]string{
				"name": name,
				"kind": kind,
				"role": role,
			},
		})
	}

	s.telset.Logger.Sugar().Infof("Initializing metrics storage '%s'", name)
	var metricStoreFactory storage.MetricStoreFactory
	var err error

	switch {
	case cfg.Prometheus != nil:
		promTelset := telset
		promTelset.Metrics = scopedMetricsFactory(name, "prometheus", "metricstore")
		httpAuth, authErr := s.resolveAuthenticator(s.telset.Host, cfg.Prometheus.Authentication, "prometheus metrics", name)
		if authErr != nil {
			return nil, authErr
		}
		metricStoreFactory, err = prometheus.NewFactoryWithConfig(
			cfg.Prometheus.Configuration,
			promTelset,
			httpAuth,
		)

	case cfg.Elasticsearch != nil:
		esTelset := telset
		esTelset.Metrics = scopedMetricsFactory(name, "elasticsearch", "metricstore")
		httpAuth, authErr := s.resolveAuthenticator(s.telset.Host, cfg.Elasticsearch.Authentication, "elasticsearch metrics", name)
		if authErr != nil {
			return nil, authErr
		}
		metricStoreFactory, err = esmetrics.NewFactory(
			context.Background(),
			*cfg.Elasticsearch,
			esTelset,
			httpAuth,
		)

	case cfg.Opensearch != nil:
		osTelset := telset
		osTelset.Metrics = scopedMetricsFactory(name, "opensearch", "metricstore")
		httpAuth, authErr := s.resolveAuthenticator(s.telset.Host, cfg.Opensearch.Authentication, "opensearch metrics", name)
		if authErr != nil {
			return nil, authErr
		}
		metricStoreFactory, err = esmetrics.NewFactory(
			context.Background(),
			*cfg.Opensearch,
			osTelset,
			httpAuth,
		)

	case cfg.ClickHouse != nil:
		chTelset := telset
		chTelset.Metrics = scopedMetricsFactory(name, "clickhouse", "metricstore")
		metricStoreFactory, err = clickhouse.NewFactory(
			context.Background(),
			*cfg.ClickHouse,
			chTelset,
		)

	default:
		err = fmt.Errorf("no metric backend configuration provided for '%s'", name)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to initialize metrics storage '%s' in '%s' extension: %w", name, s.id, err)
	}

	return metricStoreFactory, nil
}

func (s *storageExt) MetricStorageFactory(name string) (storage.MetricStoreFactory, error) {
	s.factoryMu.Lock()
	defer s.factoryMu.Unlock()

	// Return cached factory if already created
	if mf, ok := s.metricsFactories[name]; ok {
		return mf, nil
	}

	// Check if configuration exists
	cfg, ok := s.config.MetricBackends[name]
	if !ok {
		return nil, fmt.Errorf(
			"metric storage '%s' not declared in '%s' extension configuration",
			name, s.id,
		)
	}

	// Create factory on demand using helper
	metricStoreFactory, err := s.createMetricStorageFactory(name, cfg, s.telset)
	if err != nil {
		return nil, err
	}

	s.metricsFactories[name] = metricStoreFactory
	return metricStoreFactory, nil
}

// getAuthenticator retrieves an HTTP authenticator extension from the host.
// The reference resolves by exact component ID, the same way the OpenTelemetry
// Collector resolves authenticator references (configauth.Config.GetHTTPClientAuthenticator).
// An empty ID means no authenticator is configured.
func (*storageExt) getAuthenticator(host component.Host, id component.ID) (extensionauth.HTTPClient, error) {
	if id.String() == "" {
		return nil, nil
	}

	ext, found := host.GetExtensions()[id]
	if !found {
		return nil, fmt.Errorf("authenticator extension '%s' not found", id)
	}
	httpAuth, ok := ext.(extensionauth.HTTPClient)
	if !ok {
		return nil, fmt.Errorf("extension '%s' does not implement extensionauth.HTTPClient", id)
	}
	return httpAuth, nil
}

// resolveAuthenticator is a helper to resolve and validate HTTP authenticator for a backend
func (s *storageExt) resolveAuthenticator(host component.Host, authCfg config.Authentication, backendType, backendName string) (extensionauth.HTTPClient, error) {
	if authCfg.AuthenticatorID.String() == "" {
		return nil, nil
	}

	httpAuth, err := s.getAuthenticator(host, authCfg.AuthenticatorID)
	if err != nil {
		return nil, fmt.Errorf("failed to get HTTP authenticator for %s backend '%s': %w", backendType, backendName, err)
	}
	s.telset.Logger.Sugar().Infof("HTTP auth configured for %s backend '%s' with authenticator '%s'",
		backendType, backendName, authCfg.AuthenticatorID.String())
	return httpAuth, nil
}
