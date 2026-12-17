// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
)

func TestAttributeComparison_String(t *testing.T) {
	const labelsOfEntry = "level=span operator=fulltext storage=hoisted_column text_index=true key="
	for _, tc := range []struct {
		name        string
		key         string
		expectedKey string
	}{
		{
			name:        "a key within the limit",
			key:         "prompt",
			expectedKey: "prompt",
		},
		{
			name:        "a key with a space",
			key:         "the prompt",
			expectedKey: "the prompt",
		},
		{
			name:        "a key longer than the limit is cut at the limit",
			key:         strings.Repeat("k", maxListedKeyBytes+1),
			expectedKey: strings.Repeat("k", maxListedKeyBytes),
		},
		{
			name:        "a key is cut before a character that crosses the limit",
			key:         strings.Repeat("k", maxListedKeyBytes-1) + "é",
			expectedKey: strings.Repeat("k", maxListedKeyBytes-1),
		},
		{
			// The key is not valid UTF-8: no byte up to the limit starts a character.
			name:        "a key is cut to nothing when no character starts before the limit",
			key:         strings.Repeat("\x80", maxListedKeyBytes+1),
			expectedKey: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			comparison := newAttributeComparison(
				expression.LevelSpan, tc.key, expression.OpFulltext, attributeStorageHoistedColumn, true)

			assert.Equal(t, labelsOfEntry+tc.expectedKey, comparison.String())
		})
	}
}
