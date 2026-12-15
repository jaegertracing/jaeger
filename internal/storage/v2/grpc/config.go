// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"strings"
	"time"

	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/exporter/exporterhelper"

	"github.com/jaegertracing/jaeger/internal/headerforwarding"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

var (
	_ confmap.Unmarshaler = (*Config)(nil)
	_ confmap.Validator   = (*Config)(nil)
)

type Config struct {
	configgrpc.ClientConfig `mapstructure:",squash"`
	// Writer allows overriding the endpoint for writes, e.g. to an OTLP receiver.
	// If not defined the main endpoint is used for reads and writes.
	Writer configgrpc.ClientConfig `mapstructure:"writer"`

	// MaxRecvMsgSizeMiB is the maximum message size in MiB the client can receive.
	// Defaults to 4 MiB (gRPC default). Set to a larger value when the storage
	// backend returns responses exceeding 4 MiB (e.g. large traces).
	MaxRecvMsgSizeMiB int `mapstructure:"max_recv_msg_size_mib"`

	// TenancyLegacy is the legacy multi_tenancy block of this backend. The
	// tenancy options that NewFactory receives replace it (RFC 0024).
	TenancyLegacy                tenancy.Options                    `mapstructure:"multi_tenancy"`
	HeaderForwarding             []headerforwarding.ForwardedHeader `mapstructure:"header_forwarding"`
	exporterhelper.TimeoutConfig `mapstructure:",squash"`
}

func DefaultConfig() Config {
	return Config{
		TimeoutConfig: exporterhelper.TimeoutConfig{
			Timeout: time.Duration(5 * time.Second),
		},
	}
}

// Unmarshal preserves grpc-go's historical case-insensitive balancer lookup for existing configurations.
func (cfg *Config) Unmarshal(conf *confmap.Conf) error {
	if err := conf.Unmarshal(cfg); err != nil {
		return err
	}
	cfg.BalancerName = strings.ToLower(cfg.BalancerName)
	cfg.Writer.BalancerName = strings.ToLower(cfg.Writer.BalancerName)
	return nil
}

func (cfg *Config) Validate() error {
	return tenancy.ValidateLegacyOptions(cfg.TenancyLegacy)
}
