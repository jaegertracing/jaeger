// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"flag"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBindFlags(t *testing.T) {
	v := viper.New()
	c := &Config{}
	command := cobra.Command{}
	flags := &flag.FlagSet{}
	c.AddFlags(flags)
	command.PersistentFlags().AddGoFlagSet(flags)
	v.BindPFlags(command.PersistentFlags())

	err := command.ParseFlags([]string{
		"--index-prefix=tenant1",
		"--rollover=true",
		"--archive=true",
		"--timeout=150",
		"--index-date-separator=@",
		"--es.username=admin",
		"--es.password=admin",
	})
	require.NoError(t, err)

	require.NoError(t, c.InitFromViper(v))
	assert.Equal(t, "tenant1-", c.IndexPrefix)
	assert.True(t, c.Rollover)
	assert.True(t, c.Archive)
	assert.Equal(t, 150, c.MasterNodeTimeoutSeconds)
	assert.Equal(t, "@", c.IndexDateSeparator)
	assert.Equal(t, "admin", c.Username)
	assert.Equal(t, "admin", c.Password)
}

func TestInitFromViper_IndexPrefix(t *testing.T) {
	tests := []struct {
		name     string
		prefix   string
		expected string
	}{
		{"no prefix", "", ""},
		{"no trailing dash", "tenant1", "tenant1-"},
		{"trailing dash already present", "tenant1-", "tenant1-"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			v := viper.New()
			c := &Config{}
			command := cobra.Command{}
			flags := &flag.FlagSet{}
			c.AddFlags(flags)
			command.PersistentFlags().AddGoFlagSet(flags)
			v.BindPFlags(command.PersistentFlags())

			err := command.ParseFlags([]string{"--index-prefix=" + test.prefix})
			require.NoError(t, err)

			require.NoError(t, c.InitFromViper(v))
			assert.Equal(t, test.expected, c.IndexPrefix)
		})
	}
}

func TestInitFromViper_AuthFlagsBind(t *testing.T) {
	tests := []struct {
		name  string
		arg   string
		check func(t *testing.T, c *Config)
	}{
		{"token file", "--es.token-file=/etc/token", func(t *testing.T, c *Config) {
			assert.Equal(t, "/etc/token", c.TokenFilePath)
		}},
		{"api key file", "--es.api-key-file=/etc/apikey", func(t *testing.T, c *Config) {
			assert.Equal(t, "/etc/apikey", c.APIKeyFilePath)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			v := viper.New()
			c := &Config{}
			command := cobra.Command{}
			flags := &flag.FlagSet{}
			c.AddFlags(flags)
			command.PersistentFlags().AddGoFlagSet(flags)
			v.BindPFlags(command.PersistentFlags())

			require.NoError(t, command.ParseFlags([]string{test.arg}))
			require.NoError(t, c.InitFromViper(v))
			test.check(t, c)
		})
	}
}

func TestInitFromViper_TLSError(t *testing.T) {
	v := viper.New()
	c := &Config{}
	command := cobra.Command{}
	flags := &flag.FlagSet{}
	c.AddFlags(flags)
	command.PersistentFlags().AddGoFlagSet(flags)
	v.BindPFlags(command.PersistentFlags())

	err := command.ParseFlags([]string{
		"--es.tls.ca=/nonexistent/ca.crt",
	})
	require.NoError(t, err)

	err = c.InitFromViper(v)
	require.Error(t, err)
}

func TestInitFromViper_MultipleAuthMethods(t *testing.T) {
	tests := map[string][]string{
		"basic and bearer":   {"--es.username=u", "--es.password=p", "--es.token-file=/token"},
		"bearer and api key": {"--es.token-file=/token", "--es.api-key-file=/apikey"},
		"all three":          {"--es.username=u", "--es.password=p", "--es.token-file=/token", "--es.api-key-file=/apikey"},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			v := viper.New()
			c := &Config{}
			command := cobra.Command{}
			flags := &flag.FlagSet{}
			c.AddFlags(flags)
			command.PersistentFlags().AddGoFlagSet(flags)
			v.BindPFlags(command.PersistentFlags())

			require.NoError(t, command.ParseFlags(args))
			err := c.InitFromViper(v)
			require.ErrorContains(t, err, "only one of")
		})
	}
}

func initFromFlags(t *testing.T, args ...string) (*Config, error) {
	t.Helper()
	v := viper.New()
	c := &Config{}
	command := cobra.Command{}
	flags := &flag.FlagSet{}
	c.AddFlags(flags)
	command.PersistentFlags().AddGoFlagSet(flags)
	require.NoError(t, v.BindPFlags(command.PersistentFlags()))
	require.NoError(t, command.ParseFlags(args))
	err := c.InitFromViper(v)
	return c, err
}

func TestInitFromViper_IndexDateLayout(t *testing.T) {
	c, err := initFromFlags(t)
	require.NoError(t, err)
	assert.Nil(t, c.IndexDateLayout)

	c, err = initFromFlags(t, "--index-date-layout=2006-01")
	require.NoError(t, err)
	require.NotNil(t, c.IndexDateLayout)
	end, ok := c.IndexDateLayout.periodEnd("2024-02")
	require.True(t, ok)
	assert.Equal(t, time.Date(2024, time.March, 1, 0, 0, 0, 0, time.UTC), end)
}

func TestInitFromViper_IndexDateLayoutErrors(t *testing.T) {
	_, err := initFromFlags(t, "--index-date-layout=2006-Jan")
	require.ErrorContains(t, err, `date layout "2006-Jan"`)

	_, err = initFromFlags(t, "--index-date-layout=2006-01", "--rollover=true")
	require.ErrorContains(t, err, "--index-date-layout cannot be used with --rollover or --archive")

	_, err = initFromFlags(t, "--index-date-layout=2006-01", "--archive=true")
	require.ErrorContains(t, err, "--index-date-layout cannot be used with --rollover or --archive")
}
