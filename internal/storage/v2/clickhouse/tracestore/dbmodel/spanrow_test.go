// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dbmodel

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/collector/pdata/pcommon"
)

func TestComplexKeyPrefix(t *testing.T) {
	tests := []struct {
		valueType pcommon.ValueType
		want      string
	}{
		{
			valueType: pcommon.ValueTypeBytes,
			want:      "@bytes@",
		},
		{
			valueType: pcommon.ValueTypeSlice,
			want:      "@slice@",
		},
		{
			valueType: pcommon.ValueTypeMap,
			want:      "@map@",
		},
		{
			valueType: pcommon.ValueTypeStr,
			want:      "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.valueType.String(), func(t *testing.T) {
			assert.Equal(t, tt.want, ComplexKeyPrefix(tt.valueType))
		})
	}
}
