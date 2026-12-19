// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
)

// Configuration describes an Elasticsearch/OpenSearch metric backend. It extends the
// configuration shared with the trace backend with the settings that only metrics have.
type Configuration struct {
	config.Configuration `mapstructure:",squash"`
}
