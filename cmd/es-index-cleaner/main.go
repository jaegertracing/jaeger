// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"go.opentelemetry.io/collector/featuregate"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/es-index-cleaner/app"
	"github.com/jaegertracing/jaeger/internal/config"
	jaegerfeaturegate "github.com/jaegertracing/jaeger/internal/featuregate"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
)

var relativeIndexCleaner *jaegerfeaturegate.RenamedGate

func init() {
	relativeIndexCleaner = jaegerfeaturegate.NewRenamedGate(
		featuregate.GlobalRegistry().MustRegister(
			"jaeger.es.index.relativeTimeIndexDeletion",
			featuregate.StageBeta,
			featuregate.WithRegisterFromVersion("v2.21.0"),
			featuregate.WithRegisterDescription("Controls whether the indices will be deleted relative to the current time or tomorrow midnight."),
			featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/issues/6236"),
		),
		featuregate.GlobalRegistry().MustRegister(
			"es.index.relativeTimeIndexDeletion",
			featuregate.StageBeta,
			featuregate.WithRegisterFromVersion("v2.5.0"),
			featuregate.WithRegisterToVersion("v2.24.0"),
			featuregate.WithRegisterDescription("Deprecated alias for jaeger.es.index.relativeTimeIndexDeletion."),
			featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/issues/9016"),
		),
	)
}

func main() {
	logger, _ := zap.NewProduction()
	v := viper.New()
	cfg := &app.Config{}

	command := &cobra.Command{
		Use:   "jaeger-es-index-cleaner NUM_OF_DAYS http://HOSTNAME:PORT",
		Short: "Jaeger es-index-cleaner removes Jaeger indices",
		Long:  "Jaeger es-index-cleaner removes Jaeger indices",
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) != 2 {
				return errors.New("wrong number of arguments")
			}
			numOfDays, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("could not parse NUM_OF_DAYS argument: %w", err)
			}
			if numOfDays < 0 {
				return errors.New("NUM_OF_DAYS argument must be non-negative")
			}

			if err := cfg.InitFromViper(v); err != nil {
				return fmt.Errorf("failed to initialize config: %w", err)
			}

			ctx := context.Background()
			esClient, err := app.NewESClient(ctx, args[1], cfg, logger)
			if err != nil {
				return fmt.Errorf("error creating Elasticsearch client: %w", err)
			}
			i := esclient.IndicesClient{
				Client:                 esClient,
				MasterTimeoutSeconds:   cfg.MasterNodeTimeoutSeconds,
				IgnoreUnavailableIndex: true,
			}

			indices, err := i.GetJaegerIndices(ctx, cfg.IndexPrefix)
			if err != nil {
				return err
			}

			now := time.Now().UTC()
			deleteIndicesBefore := app.CalculateDeletionCutoff(now, numOfDays, relativeIndexCleaner.IsEnabled())
			if cfg.IndexDateLayout != nil {
				deleteIndicesBefore = app.CalculatePeriodEndCutoff(now, numOfDays, relativeIndexCleaner.IsEnabled())
			}
			logger.Info("Indices before this date will be deleted", zap.String("date", deleteIndicesBefore.Format(time.RFC3339)))

			filter := &app.IndexFilter{
				IndexPrefix:          cfg.IndexPrefix,
				IndexDateSeparator:   cfg.IndexDateSeparator,
				Archive:              cfg.Archive,
				Rollover:             cfg.Rollover,
				DeleteBeforeThisDate: deleteIndicesBefore,
				DateLayout:           cfg.IndexDateLayout,
			}
			logger.Info("Queried indices", zap.Any("indices", indices))
			indices = filter.Filter(indices)

			if len(indices) == 0 {
				logger.Info("No indices to delete")
				return nil
			}
			logger.Info("Deleting indices", zap.Any("indices", indices))
			return i.DeleteIndices(ctx, indices)
		},
	}

	config.AddFlags(
		v,
		command,
		cfg.AddFlags,
	)

	command.Flags().AddFlagSet(pflag.CommandLine)
	if err := command.Execute(); err != nil {
		log.Fatalln(err)
	}
}
