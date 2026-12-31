// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package lookback

import (
	"flag"
	"strings"

	"github.com/spf13/viper"
	"go.opentelemetry.io/collector/featuregate"

	"github.com/jaegertracing/jaeger/cmd/es-rollover/app"
)

const (
	unit             = "unit"
	unitCount        = "unit-count"
	defaultUnit      = "days"
	defaultUnitCount = 1
)

// Config holds configuration for index cleaner binary.
type Config struct {
	app.Config
	Unit      string
	UnitCount int
}

// AddFlags adds flags for TLS to the FlagSet.
func (*Config) AddFlags(flags *flag.FlagSet) {
	flags.String(unit, defaultUnit, "used with lookback to remove indices from read alias, one of: "+strings.Join(validUnits, ", "))
	flags.Int(unitCount, defaultUnitCount, "count of UNITs")
	// Lets an operator disable jaeger.es.rollover.relativeTimeLookback. The flag
	// writes straight into the global registry, so InitFromViper has nothing to read.
	featuregate.GlobalRegistry().RegisterFlags(flags)
}

// InitFromViper initializes config from viper.Viper.
func (c *Config) InitFromViper(v *viper.Viper) {
	c.Unit = v.GetString(unit)
	c.UnitCount = v.GetInt(unitCount)
}
