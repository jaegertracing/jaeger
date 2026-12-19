// Copyright (c) 2023 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"strings"

	"github.com/gogo/protobuf/jsonpb"

	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
)

// samplingStrategyResponseToJSON encodes a sampling strategy as the JSON
// that the /sampling endpoints serve.
func samplingStrategyResponseToJSON(protoObj *api_v2.SamplingStrategyResponse) (string, error) {
	// For backwards compatibility with Thrift-to-JSON encoding,
	// we want the output to include "strategyType":"PROBABILISTIC" when appropriate.
	// However, due to design oversight, the enum value for PROBABILISTIC is 0, so
	// we need to set EmitDefaults=true. This in turns causes null fields to be emitted too,
	// so we take care of them below.
	jsonpbMarshaler := jsonpb.Marshaler{
		EmitDefaults: true,
	}

	str, err := jsonpbMarshaler.MarshalToString(protoObj)
	if err != nil {
		return "", err
	}

	// Because we set EmitDefaults, jsonpb will also render null entries, so we remove them here.
	str = strings.ReplaceAll(str, `"probabilisticSampling":null,`, "")
	str = strings.ReplaceAll(str, `,"rateLimitingSampling":null`, "")
	str = strings.ReplaceAll(str, `,"operationSampling":null`, "")

	return str, nil
}
