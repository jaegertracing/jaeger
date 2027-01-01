// Copyright (c) 2020 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package anonymizer

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"
)

// newTrace builds a trace carrying one of every piece of text the anonymizer handles.
func newTrace() ptrace.Traces {
	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.SetSchemaUrl("https://schemas.example.com/resource")
	rs.Resource().Attributes().PutStr("service.name", "api")
	rs.Resource().Attributes().PutStr("host.name", "prod-db-7")

	ss := rs.ScopeSpans().AppendEmpty()
	ss.SetSchemaUrl("https://schemas.example.com/scope")
	ss.Scope().SetName("com.example.client")
	ss.Scope().SetVersion("1.2.3")
	ss.Scope().Attributes().PutStr("team", "payments")

	span := ss.Spans().AppendEmpty()
	span.SetName("delete")
	span.SetKind(ptrace.SpanKindServer)
	span.TraceState().FromRaw("vendor=secret")
	span.Status().SetCode(ptrace.StatusCodeError)
	span.Status().SetMessage("user 42 not found")
	span.Attributes().PutStr("http.method", "DELETE")
	span.Attributes().PutStr("user.email", "a@example.com")
	span.Attributes().PutInt("http.status_code", 404)
	span.Attributes().PutStr("error", "boom")

	event := span.Events().AppendEmpty()
	event.SetName("exception")
	event.Attributes().PutStr("exception.message", "row 42 locked")

	link := span.Links().AppendEmpty()
	link.SetSpanID([8]byte{1})
	link.TraceState().FromRaw("vendor=secret")
	link.Attributes().PutStr("reason", "retry of order 42")
	return traces
}

func firstSpan(traces ptrace.Traces) (pcommon.Resource, ptrace.ScopeSpans, ptrace.Span) {
	rs := traces.ResourceSpans().At(0)
	ss := rs.ScopeSpans().At(0)
	return rs.Resource(), ss, ss.Spans().At(0)
}

func newAnonymizer(t *testing.T, options Options) *Anonymizer {
	a := New(filepath.Join(t.TempDir(), "mapping.json"), options, zap.NewNop())
	t.Cleanup(a.Stop)
	return a
}

func TestNew(t *testing.T) {
	t.Run("loads the mapping of an earlier run", func(t *testing.T) {
		mappingFile := filepath.Join(t.TempDir(), "mapping.json")
		require.NoError(t, os.WriteFile(mappingFile, []byte(`{
			"services": {"api": "hashed_api"},
			"operations": {"[api]:delete": "hashed_api_delete"}
		}`), PermUserRW))

		a := New(mappingFile, Options{}, zap.NewNop())
		defer a.Stop()
		assert.Equal(t, "hashed_api", a.mapServiceName("api"))
		assert.Equal(t, "hashed_api_delete", a.mapOperationName("api", "delete"))
	})

	t.Run("starts empty without an earlier mapping", func(t *testing.T) {
		a := newAnonymizer(t, Options{})
		assert.Empty(t, a.mapping.Services)
	})
}

func TestNew_NullMappingFields(t *testing.T) {
	for _, content := range []string{
		`{"services": null}`,
		`{"operations": null}`,
		`{"services": null, "operations": null}`,
		`{}`,
		`{"services": {"api": "hashed_api"}, "operations": null}`,
	} {
		t.Run(content, func(t *testing.T) {
			mappingFile := filepath.Join(t.TempDir(), "mapping.json")
			require.NoError(t, os.WriteFile(mappingFile, []byte(content), PermUserRW))

			a := New(mappingFile, Options{}, zap.NewNop())
			defer a.Stop()

			traces := ptrace.NewTraces()
			rs := traces.ResourceSpans().AppendEmpty()
			rs.Resource().Attributes().PutStr("service.name", "api")
			rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty().SetName("checkout")

			require.NotPanics(t, func() {
				a.AnonymizeTraces(traces)
			})

			assert.Contains(t, a.mapping.Services, "api")
			assert.Contains(t, a.mapping.Operations, "[api]:checkout")
			if content == `{"services": {"api": "hashed_api"}, "operations": null}` {
				assert.Equal(t, map[string]any{"service.name": "hashed_api"}, rs.Resource().Attributes().AsRaw())
			}
		})
	}
}

func TestSaveMapping(t *testing.T) {
	a := newAnonymizer(t, Options{})
	a.mapServiceName("api")
	a.SaveMapping()

	reloaded := New(a.mappingFile, Options{}, zap.NewNop())
	defer reloaded.Stop()
	assert.Equal(t, map[string]string{"api": hash("api")}, reloaded.mapping.Services)

	t.Run("fail to write mapping file", func(_ *testing.T) {
		broken := Anonymizer{logger: zap.NewNop(), mappingFile: t.TempDir()}
		broken.SaveMapping() // logs the error
	})
}

func TestHash(t *testing.T) {
	assert.Equal(t, "340d8765a4dda9c2", hash("foobar"))
}

func TestMapString(t *testing.T) {
	a := &Anonymizer{}
	assert.Equal(t, "hashed_foobar", a.mapString("foobar", map[string]string{"foobar": "hashed_foobar"}))
	m := map[string]string{}
	assert.Equal(t, "340d8765a4dda9c2", a.mapString("foobar", m))
	assert.Equal(t, map[string]string{"foobar": "340d8765a4dda9c2"}, m)
}

func TestAnonymizeTracesAllFalse(t *testing.T) {
	a := newAnonymizer(t, Options{})
	traces := newTrace()
	a.AnonymizeTraces(traces)
	resource, ss, span := firstSpan(traces)

	assert.Equal(t, map[string]any{"service.name": hash("api")}, resource.Attributes().AsRaw())
	assert.Equal(t, hash("[api]:delete"), span.Name())
	assert.Equal(t, map[string]any{
		"http.method":      "DELETE",
		"http.status_code": int64(404),
		"error":            true, // free text under the error key is replaced
	}, span.Attributes().AsRaw())
	assert.Equal(t, 0, span.Events().Len())

	assert.Empty(t, traces.ResourceSpans().At(0).SchemaUrl())
	assert.Empty(t, ss.SchemaUrl())
	assert.Empty(t, ss.Scope().Name())
	assert.Empty(t, ss.Scope().Version())
	assert.Equal(t, 0, ss.Scope().Attributes().Len())
	assert.Empty(t, span.Status().Message())
	assert.Empty(t, span.TraceState().AsRaw())
	assert.Equal(t, 0, span.Links().At(0).Attributes().Len())
	assert.Empty(t, span.Links().At(0).TraceState().AsRaw())

	// Structure is kept.
	assert.Equal(t, ptrace.SpanKindServer, span.Kind())
	assert.Equal(t, ptrace.StatusCodeError, span.Status().Code())
	assert.Equal(t, pcommon.SpanID([8]byte{1}), span.Links().At(0).SpanID())
}

func TestAnonymizeTracesAllTrue(t *testing.T) {
	a := newAnonymizer(t, Options{
		HashStandardTags: true,
		HashCustomTags:   true,
		HashLogs:         true,
		HashProcess:      true,
	})
	traces := newTrace()
	a.AnonymizeTraces(traces)
	resource, ss, span := firstSpan(traces)

	assert.Equal(t, map[string]any{
		hash("host.name"): hash("prod-db-7"),
		"service.name":    hash("api"),
	}, resource.Attributes().AsRaw())
	assert.Equal(t, map[string]any{
		hash("http.method"):      hash("DELETE"),
		hash("http.status_code"): hash("404"),
		hash("error"):            hash("true"),
		hash("user.email"):       hash("a@example.com"),
	}, span.Attributes().AsRaw())

	event := span.Events().At(0)
	assert.Equal(t, hash("exception"), event.Name())
	assert.Equal(t, map[string]any{hash("exception.message"): hash("row 42 locked")}, event.Attributes().AsRaw())

	assert.Equal(t, hash("https://schemas.example.com/resource"), traces.ResourceSpans().At(0).SchemaUrl())
	assert.Equal(t, hash("https://schemas.example.com/scope"), ss.SchemaUrl())
	assert.Equal(t, hash("com.example.client"), ss.Scope().Name())
	assert.Equal(t, hash("1.2.3"), ss.Scope().Version())
	assert.Equal(t, map[string]any{hash("team"): hash("payments")}, ss.Scope().Attributes().AsRaw())
	assert.Equal(t, hash("user 42 not found"), span.Status().Message())
	assert.Equal(t, map[string]any{hash("reason"): hash("retry of order 42")}, span.Links().At(0).Attributes().AsRaw())
	assert.Empty(t, span.TraceState().AsRaw())
}

func TestAnonymizeTracesKeepsStandardAttributesFirst(t *testing.T) {
	a := newAnonymizer(t, Options{HashCustomTags: true})
	traces := ptrace.NewTraces()
	span := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.Attributes().PutStr("custom", "x")
	span.Attributes().PutStr("http.method", "GET")

	a.AnonymizeTraces(traces)

	var keys []string
	for key := range span.Attributes().All() {
		keys = append(keys, key)
	}
	assert.Equal(t, []string{"http.method", hash("custom")}, keys)
}

// OpenTelemetry SDKs send the HTTP method and status code under the current semantic convention
// names, which are standard attributes just like their OpenTracing counterparts.
func TestAnonymizeTracesKeepsSemanticConventionHTTPAttributes(t *testing.T) {
	newSpan := func(traces ptrace.Traces) ptrace.Span {
		span := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.Attributes().PutStr("http.request.method", "GET")
		span.Attributes().PutInt("http.response.status_code", 503)
		span.Attributes().PutStr("url.full", "https://example.com/users/42")
		return span
	}

	t.Run("kept in clear text by default", func(t *testing.T) {
		traces := ptrace.NewTraces()
		span := newSpan(traces)
		newAnonymizer(t, Options{}).AnonymizeTraces(traces)
		assert.Equal(t, map[string]any{
			"http.request.method":       "GET",
			"http.response.status_code": int64(503),
		}, span.Attributes().AsRaw())
	})

	t.Run("hashed with HashStandardTags", func(t *testing.T) {
		traces := ptrace.NewTraces()
		span := newSpan(traces)
		newAnonymizer(t, Options{HashStandardTags: true}).AnonymizeTraces(traces)
		assert.Equal(t, map[string]any{
			hash("http.request.method"):       hash("GET"),
			hash("http.response.status_code"): hash("503"),
		}, span.Attributes().AsRaw())
	})
}

func TestAnonymizeTracesWithoutServiceName(t *testing.T) {
	a := newAnonymizer(t, Options{HashProcess: true})
	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("host.name", "h")
	rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty().SetName("op")

	a.AnonymizeTraces(traces)

	assert.Equal(t, map[string]any{hash("host.name"): hash("h")}, rs.Resource().Attributes().AsRaw())
	assert.Equal(t, hash("[]:op"), rs.ScopeSpans().At(0).Spans().At(0).Name())
}

func TestNormalizeHTTPAttributes(t *testing.T) {
	tests := []struct {
		name  string
		value func(pcommon.Map)
		want  map[string]any
	}{
		{name: "known method kept", value: func(m pcommon.Map) { m.PutStr("http.request.method", "PATCH") }, want: map[string]any{"http.request.method": "PATCH"}},
		{name: "_OTHER kept", value: func(m pcommon.Map) { m.PutStr("http.request.method", "_OTHER") }, want: map[string]any{"http.request.method": "_OTHER"}},
		{name: "free text method replaced", value: func(m pcommon.Map) { m.PutStr("http.request.method", "GET /users/42") }, want: map[string]any{"http.request.method": "_OTHER"}},
		{name: "number method replaced", value: func(m pcommon.Map) { m.PutInt("http.method", 42) }, want: map[string]any{"http.method": "_OTHER"}},
		{name: "legacy free text method replaced", value: func(m pcommon.Map) { m.PutStr("http.method", "acme-secret") }, want: map[string]any{"http.method": "_OTHER"}},
		{name: "integer status kept", value: func(m pcommon.Map) { m.PutInt("http.response.status_code", 404) }, want: map[string]any{"http.response.status_code": int64(404)}},
		{name: "string status kept", value: func(m pcommon.Map) { m.PutStr("http.status_code", "503") }, want: map[string]any{"http.status_code": "503"}},
		{name: "status out of range dropped", value: func(m pcommon.Map) { m.PutInt("http.response.status_code", 1234) }, want: map[string]any{}},
		{name: "free text status dropped", value: func(m pcommon.Map) { m.PutStr("http.response.status_code", "user 42 not found") }, want: map[string]any{}},
		{name: "legacy free text status dropped", value: func(m pcommon.Map) { m.PutStr("http.status_code", "order 42 failed") }, want: map[string]any{}},
		{name: "padded status dropped", value: func(m pcommon.Map) { m.PutStr("http.status_code", "0200") }, want: map[string]any{}},
		{name: "whole double status kept", value: func(m pcommon.Map) { m.PutDouble("http.status_code", 200) }, want: map[string]any{"http.status_code": float64(200)}},
		{name: "fractional double status dropped", value: func(m pcommon.Map) { m.PutDouble("http.status_code", 200.5) }, want: map[string]any{}},
		{name: "out of range double status dropped", value: func(m pcommon.Map) { m.PutDouble("http.response.status_code", 600) }, want: map[string]any{}},
		{name: "NaN status dropped", value: func(m pcommon.Map) { m.PutDouble("http.status_code", math.NaN()) }, want: map[string]any{}},
		{name: "infinite status dropped", value: func(m pcommon.Map) { m.PutDouble("http.status_code", math.Inf(1)) }, want: map[string]any{}},
		{name: "boolean status dropped", value: func(m pcommon.Map) { m.PutBool("http.status_code", true) }, want: map[string]any{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newAnonymizer(t, Options{})
			traces := ptrace.NewTraces()
			span := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
			tt.value(span.Attributes())

			a.AnonymizeTraces(traces)

			assert.Equal(t, tt.want, span.Attributes().AsRaw())
		})
	}
}

func TestNormalizeSpanKindAndSamplerAttributes(t *testing.T) {
	tests := []struct {
		name  string
		value func(pcommon.Map)
		want  map[string]any
	}{
		{name: "known span kind kept", value: func(m pcommon.Map) { m.PutStr("span.kind", "server") }, want: map[string]any{"span.kind": "server"}},
		{name: "free text span kind dropped", value: func(m pcommon.Map) { m.PutStr("span.kind", "internal note for tenant 42") }, want: map[string]any{}},
		{name: "number span kind dropped", value: func(m pcommon.Map) { m.PutInt("span.kind", 2) }, want: map[string]any{}},
		{name: "known sampler type kept", value: func(m pcommon.Map) { m.PutStr("sampler.type", "probabilistic") }, want: map[string]any{"sampler.type": "probabilistic"}},
		{name: "free text sampler type dropped", value: func(m pcommon.Map) { m.PutStr("sampler.type", "acme-sampler for tenant 42") }, want: map[string]any{}},
		{name: "double sampler param kept", value: func(m pcommon.Map) { m.PutDouble("sampler.param", 0.001) }, want: map[string]any{"sampler.param": 0.001}},
		{name: "integer sampler param kept", value: func(m pcommon.Map) { m.PutInt("sampler.param", 2) }, want: map[string]any{"sampler.param": int64(2)}},
		{name: "boolean sampler param kept", value: func(m pcommon.Map) { m.PutBool("sampler.param", true) }, want: map[string]any{"sampler.param": true}},
		{name: "numeric string sampler param kept", value: func(m pcommon.Map) { m.PutStr("sampler.param", "0.5") }, want: map[string]any{"sampler.param": "0.5"}},
		{name: "free text sampler param dropped", value: func(m pcommon.Map) { m.PutStr("sampler.param", "rate for tenant 42") }, want: map[string]any{}},
		{name: "bytes sampler param dropped", value: func(m pcommon.Map) { m.PutEmptyBytes("sampler.param").FromRaw([]byte("secret")) }, want: map[string]any{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newAnonymizer(t, Options{})
			traces := ptrace.NewTraces()
			span := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
			tt.value(span.Attributes())

			a.AnonymizeTraces(traces)

			assert.Equal(t, tt.want, span.Attributes().AsRaw())
		})
	}
}

func TestNormalizeError(t *testing.T) {
	tests := []struct {
		name  string
		value func(pcommon.Map)
		want  any
	}{
		{name: "boolean kept", value: func(m pcommon.Map) { m.PutBool("error", false) }, want: false},
		{name: "true as text kept", value: func(m pcommon.Map) { m.PutStr("error", "true") }, want: "true"},
		{name: "false as text kept", value: func(m pcommon.Map) { m.PutStr("error", "false") }, want: "false"},
		{name: "free text replaced", value: func(m pcommon.Map) { m.PutStr("error", "boom") }, want: true},
		{name: "number replaced", value: func(m pcommon.Map) { m.PutInt("error", 1) }, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newAnonymizer(t, Options{})
			traces := ptrace.NewTraces()
			span := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
			tt.value(span.Attributes())

			a.AnonymizeTraces(traces)

			got, ok := span.Attributes().Get("error")
			require.True(t, ok)
			assert.Equal(t, tt.want, got.AsRaw())
		})
	}
}
