// Copyright (c) 2023 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerstorage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/extension"
	"go.opentelemetry.io/collector/extension/extensionauth"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/internal/storageconfig"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/metrics/otelmetrics"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	esmetrics "github.com/jaegertracing/jaeger/internal/storage/metricstore/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/metricstore/prometheus"
	"github.com/jaegertracing/jaeger/internal/storage/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

var _ Extension = (*storageExt)(nil)

type Extension interface {
	extension.Extension
	TraceStorageFactory(name string) (tracestore.Factory, error)
	MetricStorageFactory(name string) (storage.MetricStoreFactory, error)
	SetTenancyOptions(tenancy.Options, ...string) error
	// TenancyOptions returns the multi_tenancy block of the extension.
	TenancyOptions() tenancy.Options
}

// GetTenancyOptions returns the multi_tenancy block of the jaeger_storage
// extension in host. An edge component builds its tenancy.Manager from it.
func GetTenancyOptions(host component.Host) (tenancy.Options, error) {
	ext, err := findExtension(host)
	if err != nil {
		return tenancy.Options{}, err
	}
	return ext.TenancyOptions(), nil
}

// GetTenancyOptionsWithFallback is GetTenancyOptions for a component that has
// a legacy multi_tenancy block of its own. It returns the legacy block when
// the block of the extension is not enabled. The logger is the one of the
// calling component, so that the deprecation warning names the component
// whose legacy block it is about.
func GetTenancyOptionsWithFallback(
	host component.Host,
	legacy tenancy.Options,
	legacyLocation string,
	logger *zap.Logger,
) (tenancy.Options, error) {
	ext, err := findExtension(host)
	if err != nil {
		return tenancy.Options{}, err
	}
	return tenancy.ResolvedOptions(ext.TenancyOptions(), legacy, legacyLocation, logger), nil
}

type storageExt struct {
	config           *Config
	telset           telemetry.Settings
	factories        map[string]tracestore.Factory
	metricsFactories map[string]storage.MetricStoreFactory
	factoryMu        sync.Mutex
	tenancyOptions   map[string]tenancy.Options
}

// ConfigureTenancy supplies a server's tenancy options for the storage backends it uses.
// It can be called before or after a backend's factory is created: a memory store that
// already exists receives the tenant list.
//
// TODO: milestone M1.2 of RFC 0024 deletes ConfigureTenancy and
// SetTenancyOptions, because a memory store then takes its tenant list only
// from the block of the extension.
func ConfigureTenancy(host component.Host, options tenancy.Options, storageNames ...string) error {
	ext, err := findExtension(host)
	if err != nil {
		return err
	}
	return ext.SetTenancyOptions(options, storageNames...)
}

func (s *storageExt) TenancyOptions() tenancy.Options {
	return s.config.Tenancy
}

func (s *storageExt) SetTenancyOptions(options tenancy.Options, storageNames ...string) error {
	// A backend receives the block of the extension when it is built, and a
	// block of a server must not replace that tenant list afterwards.
	if s.config.Tenancy.Enabled {
		return nil
	}
	s.factoryMu.Lock()
	defer s.factoryMu.Unlock()

	tenants := slices.Clone(options.Tenants)
	slices.Sort(tenants)
	tenants = slices.Compact(tenants)
	options.Tenants = tenants
	if s.tenancyOptions == nil {
		s.tenancyOptions = make(map[string]tenancy.Options)
	}
	// Validate every name before storing any, so an error leaves the map unchanged.
	toStore := make([]string, 0, len(storageNames))
	for _, name := range storageNames {
		// Only a memory backend takes the block of a server. A gRPC backend
		// would send the tenant under a block that is not its own.
		if s.config.TraceBackends[name].Memory == nil {
			continue
		}
		configuredOptions := s.tenancyOptions[name]
		if s.config.TraceBackends[name].Memory != nil && configuredOptions.Enabled {
			if options.Enabled && !slices.Equal(configuredOptions.Tenants, options.Tenants) {
				return fmt.Errorf("conflicting multi_tenancy tenant lists for storage %q", name)
			}
			if !options.Enabled {
				continue
			}
		}
		if factory, initialized := s.factories[name]; initialized && s.config.TraceBackends[name].Memory != nil {
			if err := memory.ValidateTenancy(options); err != nil {
				return fmt.Errorf("failed to initialize storage '%s': %w", name, err)
			}
			// The list is applied through *memory.Factory below. Refuse a factory of
			// another type rather than leave the store accepting every tenant.
			if _, ok := factory.(*memory.Factory); !ok && options.Enabled {
				return fmt.Errorf("cannot apply multi_tenancy tenant list to storage %q: unexpected factory type %T", name, factory)
			}
		}
		toStore = append(toStore, name)
	}
	for _, name := range toStore {
		s.tenancyOptions[name] = options
		// A memory factory built before this call (for example by remote_sampling
		// starting before jaeger_query) has to learn the list now, or it keeps
		// accepting every tenant.
		if f, ok := s.factories[name].(*memory.Factory); ok {
			f.ApplyTenancy(options)
		}
	}
	return nil
}

// getStorageFactory locates the extension in Host and retrieves
// a trace storage factory from it with the given name.
func getStorageFactory(name string, host component.Host) (tracestore.Factory, error) {
	ext, err := findExtension(host)
	if err != nil {
		return nil, err
	}
	return ext.TraceStorageFactory(name)
}

// GetMetricStorageFactory locates the extension in Host and retrieves
// a metric storage factory from it with the given name.
func GetMetricStorageFactory(name string, host component.Host) (storage.MetricStoreFactory, error) {
	ext, err := findExtension(host)
	if err != nil {
		return nil, err
	}
	return ext.MetricStorageFactory(name)
}

func GetTraceStoreFactory(name string, host component.Host) (tracestore.Factory, error) {
	f, err := getStorageFactory(name, host)
	if err != nil {
		return nil, err
	}

	return f, nil
}

func GetSamplingStoreFactory(name string, host component.Host) (storage.SamplingStoreFactory, error) {
	f, err := getStorageFactory(name, host)
	if err != nil {
		return nil, err
	}

	ssf, ok := f.(storage.SamplingStoreFactory)
	if !ok {
		return nil, fmt.Errorf("storage '%s' does not support sampling store", name)
	}

	return ssf, nil
}

func GetPurger(name string, host component.Host) (storage.Purger, error) {
	f, err := getStorageFactory(name, host)
	if err != nil {
		return nil, err
	}

	purger, ok := f.(storage.Purger)
	if !ok {
		return nil, fmt.Errorf("storage '%s' does not support purging", name)
	}

	return purger, nil
}

func findExtension(host component.Host) (Extension, error) {
	var id component.ID
	var comp component.Component
	for i, ext := range host.GetExtensions() {
		if i.Type() == componentType {
			if comp != nil {
				return nil, fmt.Errorf(
					"multiple '%s' extensions are configured; declare all storage backends in a single '%s' extension",
					componentType, componentType,
				)
			}
			id, comp = i, ext
		}
	}
	if comp == nil {
		return nil, fmt.Errorf(
			"cannot find extension '%s' (make sure it's defined earlier in the config)",
			componentType,
		)
	}
	ext, ok := comp.(Extension)
	if !ok {
		return nil, fmt.Errorf("extension '%s' is not of expected type '%s'", id, componentType)
	}
	return ext, nil
}

func newStorageExt(cfg *Config, telset component.TelemetrySettings) *storageExt {
	// Initialize telemetry.Settings with host=nil, will be set in Start()
	tset := telemetry.Settings{
		Logger:         telset.Logger,
		MeterProvider:  telset.MeterProvider,
		TracerProvider: telset.TracerProvider,
	}
	return &storageExt{
		config:           cfg,
		telset:           tset,
		factories:        make(map[string]tracestore.Factory),
		metricsFactories: make(map[string]storage.MetricStoreFactory),
		tenancyOptions:   make(map[string]tenancy.Options),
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
			name, componentType,
		)
	}

	tenancyOptions := s.tenancyOptions[name]
	if s.config.Tenancy.Enabled {
		tenancyOptions = s.config.Tenancy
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
		tenancyOptions,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize storage '%s': %w", name, err)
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
		return nil, fmt.Errorf("failed to initialize metrics storage '%s': %w", name, err)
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
			name, componentType,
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
