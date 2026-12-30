// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpcserverstream

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/jaegertracing/jaeger/internal/testutils"
)

type recordingStream struct {
	grpc.ServerStream
	sent []any
}

func (*recordingStream) Context() context.Context {
	return context.Background()
}

func (s *recordingStream) SendMsg(m any) error {
	s.sent = append(s.sent, m)
	return nil
}

func TestWithContext(t *testing.T) {
	type contextKey struct{}
	original := &recordingStream{}
	ctx := context.WithValue(original.Context(), contextKey{}, "value")

	stream := WithContext(ctx, original)

	assert.Equal(t, "value", stream.Context().Value(contextKey{}))
	require.NoError(t, stream.SendMsg("message"))
	assert.Equal(t, []any{"message"}, original.sent)
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}
