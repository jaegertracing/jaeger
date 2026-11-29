// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/spf13/viper"
	"go.opentelemetry.io/collector/config/configtls"
	"go.opentelemetry.io/collector/featuregate"

	"github.com/jaegertracing/jaeger/internal/config/tlscfg"
)

const (
	indexPrefix        = "index-prefix"
	archive            = "archive"
	rollover           = "rollover"
	timeout            = "timeout"
	indexDateSeparator = "index-date-separator"
	indexDateLayout    = "index-date-layout"
	username           = "es.username"
	password           = "es.password"
	tokenFile          = "es.token-file"   //nolint:gosec // G101: flag name, not a credential
	apiKeyFile         = "es.api-key-file" //nolint:gosec // G101: flag name, not a credential
)

var tlsFlagsCfg = tlscfg.ClientFlagsConfig{Prefix: "es"}

// Config holds configuration for index cleaner binary.
type Config struct {
	IndexPrefix              string
	Archive                  bool
	Rollover                 bool
	MasterNodeTimeoutSeconds int
	IndexDateSeparator       string
	IndexDateLayout          *DateLayout
	Username                 string
	Password                 string
	TokenFilePath            string
	APIKeyFilePath           string
	TLSEnabled               bool
	TLSConfig                configtls.ClientConfig
}

// AddFlags adds flags for TLS to the FlagSet.
func (*Config) AddFlags(flags *flag.FlagSet) {
	flags.String(indexPrefix, "", "Index prefix")
	flags.Bool(archive, false, "Whether to remove archive indices. It works only for rollover")
	flags.Bool(rollover, false, "Whether to remove indices created by rollover")
	flags.Int(timeout, 120, "Number of seconds to wait for master node response")
	flags.String(indexDateSeparator, "-", "Index date separator")
	flags.String(indexDateLayout, "", "Go time layout of the date in periodic index names, the same as the "+
		"storage's rotation.periodic.date_layout, e.g. 2006-01 for monthly or 2006 for yearly indices. When set, "+
		"an index is deleted only once the whole period it covers is older than NUM_OF_DAYS, and "+
		"--index-date-separator is not used. Not supported with --rollover or --archive")
	flags.String(username, "", "The username required by storage")
	flags.String(password, "", "The password required by storage")
	flags.String(tokenFile, "", "Path to a file containing bearer token")
	flags.String(apiKeyFile, "", "Path to a file containing API key")
	tlsFlagsCfg.AddFlags(flags)
	featuregate.GlobalRegistry().RegisterFlags(flags)
}

// InitFromViper initializes config from viper.Viper.
func (c *Config) InitFromViper(v *viper.Viper) error {
	c.IndexPrefix = v.GetString(indexPrefix)
	if c.IndexPrefix != "" && !strings.HasSuffix(c.IndexPrefix, "-") {
		c.IndexPrefix += "-"
	}

	c.Archive = v.GetBool(archive)
	c.Rollover = v.GetBool(rollover)
	c.MasterNodeTimeoutSeconds = v.GetInt(timeout)
	c.IndexDateSeparator = v.GetString(indexDateSeparator)
	c.IndexDateLayout = nil
	if layout := v.GetString(indexDateLayout); layout != "" {
		if c.Archive || c.Rollover {
			return fmt.Errorf("--%s cannot be used with --%s or --%s", indexDateLayout, rollover, archive)
		}
		dateLayout, err := ParseDateLayout(layout)
		if err != nil {
			return err
		}
		c.IndexDateLayout = dateLayout
	}
	c.Username = v.GetString(username)
	c.Password = v.GetString(password)
	c.TokenFilePath = v.GetString(tokenFile)
	c.APIKeyFilePath = v.GetString(apiKeyFile)
	tlsCfg, err := tlsFlagsCfg.InitFromViper(v)
	if err != nil {
		return err
	}
	c.TLSConfig = tlsCfg
	return validateAuthFlags(c.Username, c.Password, c.TokenFilePath, c.APIKeyFilePath)
}

// validateAuthFlags rejects configuring more than one authentication method.
// The shared auth stack adds an Authorization header per configured method, so
// more than one would emit multiple Authorization headers, which ES/OS reject.
func validateAuthFlags(username, password, tokenFilePath, apiKeyFilePath string) error {
	basicAuth := username != "" && password != ""
	authMethods := 0
	for _, set := range []bool{basicAuth, tokenFilePath != "", apiKeyFilePath != ""} {
		if set {
			authMethods++
		}
	}
	if authMethods > 1 {
		return errors.New("only one of basic auth (--es.username/--es.password), --es.token-file, or --es.api-key-file may be configured")
	}
	return nil
}
