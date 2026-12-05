// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package fixtures

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestGeneratedFilesAreCurrent(t *testing.T) {
	generated, err := GeneratedFiles()
	require.NoError(t, err)
	require.Len(t, generated, 2*len(Names()))
	for fileName, content := range generated {
		committed, err := files.ReadFile(fileName)
		require.NoError(t, err)
		assert.Equal(t, string(content), string(committed),
			"%s is stale, run 'go generate ./internal/servicehops/fixtures'", fileName)
	}
}

func TestReadFixture(t *testing.T) {
	traces, err := ReadTraces("F01-chain")
	require.NoError(t, err)
	assert.Equal(t, 10, traces.SpanCount())

	expected, err := ReadExpected("F01-chain")
	require.NoError(t, err)
	assert.Len(t, expected.SpanIDs, 10)
	assert.Len(t, expected.Nodes, 4)
	assert.Len(t, expected.Links, 3)
}

func TestReadFixture_UnknownName(t *testing.T) {
	_, err := ReadTraces("no-such-fixture")
	require.Error(t, err)
	_, err = ReadExpected("no-such-fixture")
	require.Error(t, err)
}

func TestMaterialize(t *testing.T) {
	specYAML := `
trace:
  - {id: a1, service: A, kind: client, name: GET /b, duration: 5, error: true}
  - {id: b1, parent: a1, service: B, instance: "7"}
expect:
  nodes:
    - {entry: a1, spans: [a1]}
    - {entry: b1, spans: [b1], parent: a1, caller: a1}
  links:
    - {caller: [A], callee: [B], hops: 1}
`
	tracesJSON, expectedJSON, err := materialize("test", []byte(specYAML))
	require.NoError(t, err)

	a1, b1 := "089c1307b5454527", "08a60307b54d7e7c"
	wantExpectedJSON := `{
		"spanIds": {"a1": "` + a1 + `", "b1": "` + b1 + `"},
		"nodes": [
			{"entry": "` + a1 + `", "spans": ["` + a1 + `"], "service": "A", "endpoint": "GET /b"},
			{"entry": "` + b1 + `", "spans": ["` + b1 + `"], "parent": "` + a1 + `", "caller": "` + a1 + `",
			 "service": "B", "instance": "7", "endpoint": "b1"}
		],
		"links": [{"caller": ["A"], "callee": ["B"], "hops": 1}]
	}`
	assert.JSONEq(t, wantExpectedJSON, string(expectedJSON))
	wantTracesJSON := `{"resourceSpans": [
		{
			"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "A"}}]},
			"scopeSpans": [{"scope": {}, "spans": [{
				"traceId": "69d061a9c5757277b806e99413dd99a5", "spanId": "` + a1 + `",
				"name": "GET /b", "kind": 3, "startTimeUnixNano": "1767225600000000000",
				"endTimeUnixNano": "1767225600005000000", "status": {"code": 2}
			}]}]
		},
		{
			"resource": {"attributes": [
				{"key": "service.name", "value": {"stringValue": "B"}},
				{"key": "service.instance.id", "value": {"stringValue": "7"}}
			]},
			"scopeSpans": [{"scope": {}, "spans": [{
				"traceId": "69d061a9c5757277b806e99413dd99a5", "spanId": "` + b1 + `", "parentSpanId": "` + a1 + `",
				"name": "b1", "startTimeUnixNano": "1767225600001000000",
				"endTimeUnixNano": "1767225600001000000", "status": {}
			}]}]
		}
	]}`
	assert.JSONEq(t, wantTracesJSON, string(tracesJSON))
}

func TestMaterialize_Errors(t *testing.T) {
	tests := []struct {
		name     string
		specYAML string
		errorMsg string
	}{
		{
			name:     "unknown field",
			specYAML: "trace:\n  - {id: a1, servise: A}\n",
			errorMsg: "field servise not found",
		},
		{
			name:     "unknown kind",
			specYAML: "trace:\n  - {id: a1, service: A, kind: sever}\n",
			errorMsg: `span a1 has unknown kind "sever"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := materialize("test", []byte(test.specYAML))
			require.ErrorContains(t, err, test.errorMsg)
		})
	}
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}
