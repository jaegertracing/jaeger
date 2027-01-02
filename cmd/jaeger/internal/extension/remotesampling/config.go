// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package remotesampling

import (
	"errors"
	"math"
	"time"

	"github.com/asaskevich/govalidator"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/confmap"

	"github.com/jaegertracing/jaeger/internal/sampling/samplingstrategy/adaptive"
)

var (
	errNoProvider                   = errors.New("no sampling strategy provider specified, expecting 'adaptive' or 'file'")
	errMultipleProviders            = errors.New("only one sampling strategy provider can be specified, 'adaptive' or 'file'")
	errNegativeInterval             = errors.New("reload interval must be a positive value, or zero to disable automatic reloading")
	errLeaderLeaseRefreshInterval   = errors.New("leader_lease_refresh_interval must be a positive value")
	errFollowerLeaseRefreshInterval = errors.New("follower_lease_refresh_interval must be a positive value")
)

var (
	_ component.Config  = (*Config)(nil)
	_ confmap.Validator = (*Config)(nil)
)

type Config struct {
	File     configoptional.Optional[FileConfig]              `mapstructure:"file"`
	Adaptive configoptional.Optional[AdaptiveConfig]          `mapstructure:"adaptive"`
	HTTP     configoptional.Optional[confighttp.ServerConfig] `mapstructure:"http"`
	GRPC     configoptional.Optional[configgrpc.ServerConfig] `mapstructure:"grpc"`
}

type FileConfig struct {
	// File specifies a local file as the source of sampling strategies.
	Path string `mapstructure:"path"`
	// ReloadInterval is the time interval to check and reload sampling strategies file
	ReloadInterval time.Duration `mapstructure:"reload_interval"`
	// DefaultSamplingProbability is the sampling probability used by the Strategy Store for static sampling
	DefaultSamplingProbability float64 `mapstructure:"default_sampling_probability" valid:"range(0|1)"`
}

type AdaptiveConfig struct {
	// SamplingStore is the name of the storage defined in the jaegerstorage extension.
	SamplingStore string `valid:"required" mapstructure:"sampling_store"`
	// StorageExtensionID is the ID of the jaeger_storage extension that declares
	// the storage named in SamplingStore (see jaegerstorage.GetExtension).
	StorageExtensionID component.ID `mapstructure:"storage_extension"`

	adaptive.Options `mapstructure:",squash"`
}

func (cfg *Config) Validate() error {
	if !cfg.File.HasValue() && !cfg.Adaptive.HasValue() {
		return errNoProvider
	}

	if cfg.File.HasValue() && cfg.Adaptive.HasValue() {
		return errMultipleProviders
	}

	if cfg.File.HasValue() {
		fileCfg := cfg.File.Get()
		if fileCfg.ReloadInterval < 0 {
			return errNegativeInterval
		}
		// validate file config fields
		_, err := govalidator.ValidateStruct(fileCfg)
		if err != nil {
			return err
		}
	}

	if cfg.Adaptive.HasValue() {
		adaptiveCfg := cfg.Adaptive.Get()
		// Validate adaptive config fields
		_, err := govalidator.ValidateStruct(adaptiveCfg)
		if err != nil {
			return err
		}
		// Leader election uses these intervals for time.NewTicker, which panics on non-positive values.
		if adaptiveCfg.LeaderLeaseRefreshInterval <= 0 {
			return errLeaderLeaseRefreshInterval
		}
		if adaptiveCfg.FollowerLeaseRefreshInterval <= 0 {
			return errFollowerLeaseRefreshInterval
		}
		if adaptiveCfg.CalculationInterval <= 0 || adaptiveCfg.AggregationBuckets <= 0 {
			return adaptive.ErrNonZero
		}
		if adaptiveCfg.BucketsForCalculation < 1 {
			return adaptive.ErrBucketsForCalculation
		}
		if adaptiveCfg.TargetSamplesPerSecond <= 0 || math.IsNaN(adaptiveCfg.TargetSamplesPerSecond) || math.IsInf(adaptiveCfg.TargetSamplesPerSecond, 0) {
			return adaptive.ErrTargetSamplesPerSecond
		}
	}

	return nil
}
