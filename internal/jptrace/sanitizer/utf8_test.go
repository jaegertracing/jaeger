// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package sanitizer

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	collecttrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

func invalidUTF8() string {
	s, _ := hex.DecodeString("fefeffff")
	return string(s)
}

func getBytesValueFromString(s string) pcommon.Value {
	b := pcommon.NewValueBytes()
	b.Bytes().Append([]byte(s)...)
	return b
}

type acceptingTraceServer struct {
	collecttrace.UnimplementedTraceServiceServer
}

func (*acceptingTraceServer) Export(
	context.Context,
	*collecttrace.ExportTraceServiceRequest,
) (*collecttrace.ExportTraceServiceResponse, error) {
	return &collecttrace.ExportTraceServiceResponse{}, nil
}

func startOTLPGRPCServer(t *testing.T) *grpc.ClientConn {
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	collecttrace.RegisterTraceServiceServer(server, &acceptingTraceServer{})

	go func() {
		_ = server.Serve(listener)
	}()

	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, listener.Close())
	})

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return listener.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
	})
	return conn
}

var utf8EncodingTests = []struct {
	name          string
	key           string
	value         string
	expectedKey   string
	expectedValue pcommon.Value
}{
	{
		name:          "valid key + valid value",
		key:           "key",
		value:         "value",
		expectedKey:   "key",
		expectedValue: pcommon.NewValueStr("value"),
	},
	{
		name:          "invalid key + valid value",
		key:           invalidUTF8(),
		value:         "value",
		expectedKey:   "invalid-tag-key-1",
		expectedValue: getBytesValueFromString(invalidUTF8() + ":value"),
	},
	{
		name:          "valid key + invalid value",
		key:           "key",
		value:         invalidUTF8(),
		expectedKey:   "key",
		expectedValue: getBytesValueFromString(invalidUTF8()),
	},
	{
		name:          "invalid key + invalid value",
		key:           invalidUTF8(),
		value:         invalidUTF8(),
		expectedKey:   "invalid-tag-key-1",
		expectedValue: getBytesValueFromString(fmt.Sprintf("%s:%s", invalidUTF8(), invalidUTF8())),
	},
}

func TestUTF8Sanitizer_SanitizesResourceSpanAttributes(t *testing.T) {
	tests := utf8EncodingTests
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			traces := ptrace.NewTraces()
			traces.
				ResourceSpans().
				AppendEmpty().
				Resource().
				Attributes().
				PutStr(test.key, test.value)
			sanitizer := NewUTF8Sanitizer()
			sanitized := sanitizer(traces)
			value, ok := sanitized.
				ResourceSpans().
				At(0).
				Resource().
				Attributes().
				Get(test.expectedKey)
			require.True(t, ok)
			require.Equal(t, test.expectedValue, value)
		})
	}
}

func TestUTF8Sanitizer_SanitizesScopeSpanAttributes(t *testing.T) {
	tests := utf8EncodingTests
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			traces := ptrace.NewTraces()
			traces.
				ResourceSpans().
				AppendEmpty().
				ScopeSpans().
				AppendEmpty().
				Scope().
				Attributes().
				PutStr(test.key, test.value)
			sanitizer := NewUTF8Sanitizer()
			sanitized := sanitizer(traces)
			value, ok := sanitized.
				ResourceSpans().
				At(0).
				ScopeSpans().
				At(0).
				Scope().
				Attributes().
				Get(test.expectedKey)
			require.True(t, ok)
			require.Equal(t, test.expectedValue, value)
		})
	}
}

func TestUTF8Sanitizer_SanitizesSpanAttributes(t *testing.T) {
	tests := utf8EncodingTests
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			traces := ptrace.NewTraces()
			traces.
				ResourceSpans().
				AppendEmpty().
				ScopeSpans().
				AppendEmpty().
				Spans().
				AppendEmpty().
				Attributes().
				PutStr(test.key, test.value)
			sanitizer := NewUTF8Sanitizer()
			sanitized := sanitizer(traces)
			value, ok := sanitized.
				ResourceSpans().
				At(0).
				ScopeSpans().
				At(0).
				Spans().
				At(0).
				Attributes().
				Get(test.expectedKey)
			require.True(t, ok)
			require.Equal(t, test.expectedValue, value)
		})
	}
}

func TestUTF8Sanitizer_SanitizesSpanEventAttributes(t *testing.T) {
	tests := utf8EncodingTests
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			traces := ptrace.NewTraces()
			traces.
				ResourceSpans().
				AppendEmpty().
				ScopeSpans().
				AppendEmpty().
				Spans().
				AppendEmpty().
				Events().
				AppendEmpty().
				Attributes().
				PutStr(test.key, test.value)
			sanitized := NewUTF8Sanitizer()(traces)
			value, ok := sanitized.
				ResourceSpans().
				At(0).
				ScopeSpans().
				At(0).
				Spans().
				At(0).
				Events().
				At(0).
				Attributes().
				Get(test.expectedKey)
			require.True(t, ok)
			require.Equal(t, test.expectedValue, value)
		})
	}
}

func TestUTF8Sanitizer_SanitizesSpanLinkAttributes(t *testing.T) {
	tests := utf8EncodingTests
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			traces := ptrace.NewTraces()
			traces.
				ResourceSpans().
				AppendEmpty().
				ScopeSpans().
				AppendEmpty().
				Spans().
				AppendEmpty().
				Links().
				AppendEmpty().
				Attributes().
				PutStr(test.key, test.value)
			sanitized := NewUTF8Sanitizer()(traces)
			value, ok := sanitized.
				ResourceSpans().
				At(0).
				ScopeSpans().
				At(0).
				Spans().
				At(0).
				Links().
				At(0).
				Attributes().
				Get(test.expectedKey)
			require.True(t, ok)
			require.Equal(t, test.expectedValue, value)
		})
	}
}

func TestUTF8Sanitizer_SanitizesInvalidSpanName(t *testing.T) {
	traces := ptrace.NewTraces()
	span := traces.
		ResourceSpans().
		AppendEmpty().
		ScopeSpans().
		AppendEmpty().
		Spans().
		AppendEmpty()
	span.SetName(invalidUTF8())

	sanitizedSpan := NewUTF8Sanitizer()(traces).
		ResourceSpans().
		At(0).
		ScopeSpans().
		At(0).
		Spans().
		At(0)
	require.Equal(t, invalidSpanName, sanitizedSpan.Name())
	value, ok := sanitizedSpan.Attributes().Get(invalidSpanName)
	require.True(t, ok)
	require.Equal(t, getBytesValueFromString(invalidUTF8()), value)
}

func TestUTF8Sanitizer_SanitizesInvalidSpanEventName(t *testing.T) {
	traces := ptrace.NewTraces()
	event := traces.
		ResourceSpans().
		AppendEmpty().
		ScopeSpans().
		AppendEmpty().
		Spans().
		AppendEmpty().
		Events().
		AppendEmpty()
	event.SetName(invalidUTF8())

	sanitizedEvent := NewUTF8Sanitizer()(traces).
		ResourceSpans().
		At(0).
		ScopeSpans().
		At(0).
		Spans().
		At(0).
		Events().
		At(0)
	require.Equal(t, invalidEventName, sanitizedEvent.Name())
	value, ok := sanitizedEvent.Attributes().Get(invalidEventName)
	require.True(t, ok)
	require.Equal(t, getBytesValueFromString(invalidUTF8()), value)
}

func TestUTF8Sanitizer_SanitizesInvalidSpanStatusMessage(t *testing.T) {
	traces := ptrace.NewTraces()
	span := traces.
		ResourceSpans().
		AppendEmpty().
		ScopeSpans().
		AppendEmpty().
		Spans().
		AppendEmpty()
	span.Status().SetMessage(invalidUTF8())

	sanitizedSpan := NewUTF8Sanitizer()(traces).
		ResourceSpans().
		At(0).
		ScopeSpans().
		At(0).
		Spans().
		At(0)
	require.Equal(t, invalidStatusMessage, sanitizedSpan.Status().Message())
	value, ok := sanitizedSpan.Attributes().Get(invalidStatusMessage)
	require.True(t, ok)
	require.Equal(t, getBytesValueFromString(invalidUTF8()), value)
}

func TestUTF8Sanitizer_DoesNotSanitizeValidSpanName(t *testing.T) {
	traces := ptrace.NewTraces()
	traces.
		ResourceSpans().
		AppendEmpty().
		ScopeSpans().
		AppendEmpty().
		Spans().
		AppendEmpty().
		SetName("name")
	sanitizer := NewUTF8Sanitizer()
	sanitized := sanitizer(traces)
	name := sanitized.
		ResourceSpans().
		At(0).
		ScopeSpans().
		At(0).
		Spans().
		At(0).
		Name()
	require.Equal(t, "name", name)
}

func TestUTF8Sanitizer_SanitizesReadOnlyEventAndStatus(t *testing.T) {
	traces := ptrace.NewTraces()
	span := traces.
		ResourceSpans().
		AppendEmpty().
		ScopeSpans().
		AppendEmpty().
		Spans().
		AppendEmpty()
	event := span.Events().AppendEmpty()
	event.SetName(invalidUTF8())
	event.Attributes().PutStr("event-attribute", invalidUTF8())
	span.Status().SetMessage(invalidUTF8())
	traces.MarkReadOnly()

	sanitized := NewUTF8Sanitizer()(traces)

	originalSpan := traces.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
	require.Equal(t, invalidUTF8(), originalSpan.Events().At(0).Name())
	require.Equal(t, invalidUTF8(), originalSpan.Status().Message())
	originalValue, ok := originalSpan.Events().At(0).Attributes().Get("event-attribute")
	require.True(t, ok)
	require.Equal(t, invalidUTF8(), originalValue.Str())

	sanitizedSpan := sanitized.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
	require.Equal(t, invalidEventName, sanitizedSpan.Events().At(0).Name())
	require.Equal(t, invalidStatusMessage, sanitizedSpan.Status().Message())
	sanitizedValue, ok := sanitizedSpan.Events().At(0).Attributes().Get("event-attribute")
	require.True(t, ok)
	require.Equal(t, getBytesValueFromString(invalidUTF8()), sanitizedValue)
}

func TestUTF8Sanitizer_ProducesOTLPGRPCDecodableTrace(t *testing.T) {
	traces := ptrace.NewTraces()
	span := traces.
		ResourceSpans().
		AppendEmpty().
		ScopeSpans().
		AppendEmpty().
		Spans().
		AppendEmpty()
	span.Status().SetMessage(invalidUTF8())
	event := span.Events().AppendEmpty()
	event.SetName(invalidUTF8())
	event.Attributes().PutStr("event-attribute", invalidUTF8())

	sanitized := NewUTF8Sanitizer()(traces)
	client := ptraceotlp.NewGRPCClient(startOTLPGRPCServer(t))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	_, err := client.Export(ctx, ptraceotlp.NewExportRequestFromTraces(sanitized))
	require.NoError(t, err)
}

func TestUTF8Sanitizer_RemovesInvalidKeys(t *testing.T) {
	k1 := fmt.Sprintf("%s-%d", invalidUTF8(), 1)
	k2 := fmt.Sprintf("%s-%d", invalidUTF8(), 2)

	traces := ptrace.NewTraces()
	attributes := traces.
		ResourceSpans().
		AppendEmpty().
		Resource().
		Attributes()

	attributes.PutStr(k1, "v1")
	attributes.PutStr(k2, "v2")

	sanitizer := NewUTF8Sanitizer()
	sanitized := sanitizer(traces)
	_, ok := sanitized.
		ResourceSpans().
		At(0).
		Resource().
		Attributes().
		Get(k1)
	require.False(t, ok)

	sanitizer = NewUTF8Sanitizer()
	sanitized = sanitizer(traces)
	_, ok = sanitized.
		ResourceSpans().
		At(0).
		Resource().
		Attributes().
		Get(k2)
	require.False(t, ok)
}

func TestUTF8Sanitizer_DoesNotSanitizeNonStringAttributeValue(t *testing.T) {
	traces := ptrace.NewTraces()
	traces.
		ResourceSpans().
		AppendEmpty().
		Resource().
		Attributes().
		PutInt("key", 99)
	sanitizer := NewUTF8Sanitizer()
	sanitized := sanitizer(traces)
	value, ok := sanitized.
		ResourceSpans().
		At(0).
		Resource().
		Attributes().
		Get("key")
	require.True(t, ok)
	require.EqualValues(t, 99, value.Int())
}

func TestUTF8Sanitizer_SanitizesNonStringAttributeValueWithInvalidKey(t *testing.T) {
	traces := ptrace.NewTraces()
	traces.
		ResourceSpans().
		AppendEmpty().
		Resource().
		Attributes().
		PutInt(invalidUTF8(), 99)
	sanitizer := NewUTF8Sanitizer()
	sanitized := sanitizer(traces)
	value, ok := sanitized.
		ResourceSpans().
		At(0).
		Resource().
		Attributes().
		Get("invalid-tag-key-1")
	require.True(t, ok)
	require.Equal(t, getBytesValueFromString(invalidUTF8()+":99"), value)
}

func TestUTF8Sanitizer_SanitizesMultipleAttributesWithInvalidKeys(t *testing.T) {
	k1 := fmt.Sprintf("%s-%d", invalidUTF8(), 1)
	k2 := fmt.Sprintf("%s-%d", invalidUTF8(), 2)
	traces := ptrace.NewTraces()
	attributes := traces.
		ResourceSpans().
		AppendEmpty().
		Resource().
		Attributes()

	attributes.PutStr(k1, "v1")
	attributes.PutStr(k2, "v2")

	sanitizer := NewUTF8Sanitizer()
	sanitized := sanitizer(traces)
	got := sanitized.
		ResourceSpans().
		At(0).
		Resource().
		Attributes()
	require.Equal(t, 2, got.Len())

	expectedValues := []pcommon.Value{
		getBytesValueFromString(k1 + ":v1"),
		getBytesValueFromString(k2 + ":v2"),
	}
	value, ok := got.
		Get("invalid-tag-key-1")
	require.True(t, ok)
	require.Contains(t, expectedValues, value)
	checked := value

	value, ok = got.
		Get("invalid-tag-key-2")
	require.True(t, ok)
	require.NotEqual(t, checked, value)
	require.Contains(t, expectedValues, value)
}

func TestUTF8Sanitizer_PreservesExistingMarkerAttributes(t *testing.T) {
	traces := ptrace.NewTraces()
	span := traces.
		ResourceSpans().
		AppendEmpty().
		ScopeSpans().
		AppendEmpty().
		Spans().
		AppendEmpty()
	span.SetName(invalidUTF8())
	span.Status().SetMessage(invalidUTF8())
	span.Attributes().PutStr(invalidSpanName, "user-span-name")
	span.Attributes().PutStr(invalidStatusMessage, "user-status-message")
	span.Attributes().PutStr(invalidStatusMessage+"-1", "user-status-message-1")
	event := span.Events().AppendEmpty()
	event.SetName(invalidUTF8())
	event.Attributes().PutStr(invalidEventName, "user-event-name")

	sanitizedSpan := NewUTF8Sanitizer()(traces).
		ResourceSpans().
		At(0).
		ScopeSpans().
		At(0).
		Spans().
		At(0)
	sanitizedEvent := sanitizedSpan.Events().At(0)

	expected := map[string]pcommon.Value{
		invalidSpanName:             pcommon.NewValueStr("user-span-name"),
		invalidSpanName + "-1":      getBytesValueFromString(invalidUTF8()),
		invalidStatusMessage:        pcommon.NewValueStr("user-status-message"),
		invalidStatusMessage + "-1": pcommon.NewValueStr("user-status-message-1"),
		invalidStatusMessage + "-2": getBytesValueFromString(invalidUTF8()),
	}
	require.Equal(t, len(expected), sanitizedSpan.Attributes().Len())
	for key, want := range expected {
		value, ok := sanitizedSpan.Attributes().Get(key)
		require.True(t, ok, key)
		require.Equal(t, want, value, key)
	}

	require.Equal(t, 2, sanitizedEvent.Attributes().Len())
	value, ok := sanitizedEvent.Attributes().Get(invalidEventName)
	require.True(t, ok)
	require.Equal(t, pcommon.NewValueStr("user-event-name"), value)
	value, ok = sanitizedEvent.Attributes().Get(invalidEventName + "-1")
	require.True(t, ok)
	require.Equal(t, getBytesValueFromString(invalidUTF8()), value)
}

func TestUTF8Sanitizer_InvalidKeyDoesNotOverwriteExistingGeneratedKey(t *testing.T) {
	traces := ptrace.NewTraces()
	attributes := traces.
		ResourceSpans().
		AppendEmpty().
		ScopeSpans().
		AppendEmpty().
		Spans().
		AppendEmpty().
		Events().
		AppendEmpty().
		Attributes()
	attributes.PutStr(invalidTagKey+"-1", "user-value")
	attributes.PutStr(invalidUTF8(), "value")

	sanitized := NewUTF8Sanitizer()(traces).
		ResourceSpans().
		At(0).
		ScopeSpans().
		At(0).
		Spans().
		At(0).
		Events().
		At(0).
		Attributes()

	require.Equal(t, 2, sanitized.Len())
	value, ok := sanitized.Get(invalidTagKey + "-1")
	require.True(t, ok)
	require.Equal(t, pcommon.NewValueStr("user-value"), value)
	value, ok = sanitized.Get(invalidTagKey + "-2")
	require.True(t, ok)
	require.Equal(t, getBytesValueFromString(invalidUTF8()+":value"), value)
}

// denseCollisionAttributes returns attributes holding invalidTagKey-1..n and invalidSpanName,
// invalidSpanName-1..n, followed by n keys that are not valid UTF-8.
func denseCollisionAttributes(attributes pcommon.Map, n int) {
	attributes.PutStr(invalidSpanName, "user")
	for i := 1; i <= n; i++ {
		attributes.PutStr(fmt.Sprintf("%s-%d", invalidTagKey, i), "user")
		attributes.PutStr(fmt.Sprintf("%s-%d", invalidSpanName, i), "user")
	}
	for i := 0; i < n; i++ {
		attributes.PutStr(fmt.Sprintf("%s%d", invalidUTF8(), i), "value")
	}
}

func TestUTF8Sanitizer_DenseKeyCollisions(t *testing.T) {
	const n = 100
	traces := ptrace.NewTraces()
	span := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName(invalidUTF8())
	denseCollisionAttributes(span.Attributes(), n)

	attributes := NewUTF8Sanitizer()(traces).ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Attributes()

	require.Equal(t, 2+3*n, attributes.Len())
	for i := 1; i <= n; i++ {
		value, ok := attributes.Get(fmt.Sprintf("%s-%d", invalidTagKey, i))
		require.True(t, ok)
		require.Equal(t, pcommon.NewValueStr("user"), value)
		value, ok = attributes.Get(fmt.Sprintf("%s-%d", invalidTagKey, n+i))
		require.True(t, ok)
		require.Equal(t, pcommon.ValueTypeBytes, value.Type())
	}
	value, ok := attributes.Get(fmt.Sprintf("%s-%d", invalidSpanName, n+1))
	require.True(t, ok)
	require.Equal(t, getBytesValueFromString(invalidUTF8()), value)
}

func BenchmarkUTF8Sanitizer_DenseKeyCollisions(b *testing.B) {
	const n = 2000
	traces := ptrace.NewTraces()
	span := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName(invalidUTF8())
	denseCollisionAttributes(span.Attributes(), n)
	traces.MarkReadOnly()

	sanitize := NewUTF8Sanitizer()
	b.ResetTimer()
	for b.Loop() {
		sanitize(traces)
	}
}
