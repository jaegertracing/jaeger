// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"context"
	"errors"
	"reflect"

	"google.golang.org/grpc"
	"google.golang.org/grpc/encoding"
	grpcproto "google.golang.org/grpc/encoding/proto"
	"google.golang.org/grpc/mem"
)

const (
	pdataInternalPackage = "go.opentelemetry.io/collector/pdata/internal"
	traceRequestTypeName = "ExportTraceServiceRequest"
)

// NewGRPCServerOption returns a server codec option that guards pdata OTLP
// trace requests before delegating to the registered proto codec.
//
// grpc.ForceServerCodecV2 makes the server use this codec for every method
// and content-subtype. Without it, the server looks up the codec registered
// under the request's content-subtype, falling back to "proto". Jaeger
// binaries register only "proto" codecs (grpc-go's, pdata's and gogocodec, each
// wrapping the previous one), so every subtype already resolved to the
// registered "proto" codec. The guard resolves that codec on each call, so it
// uses exactly the codec the default selection would use.
func NewGRPCServerOption() (grpc.ServerOption, error) {
	return buildGRPCServerOption(defaultLimits)
}

func buildGRPCServerOption(limits limits) (grpc.ServerOption, error) {
	if err := validateLimits(limits); err != nil {
		return nil, err
	}
	return newGRPCServerOptionWithCodec(limits, registeredProtoCodec)
}

func registeredProtoCodec() encoding.CodecV2 {
	return encoding.GetCodecV2(grpcproto.Name)
}

func newGRPCServerOptionWithCodec(limits limits, delegate func() encoding.CodecV2) (grpc.ServerOption, error) {
	if delegate() == nil {
		return nil, errors.New("gRPC proto CodecV2 is not registered")
	}
	return grpc.ForceServerCodecV2(&guardCodec{
		delegate:    delegate,
		limits:      limits,
		shouldGuard: isTraceExportRequest,
	}), nil
}

// GetGRPCServerOptions implements extensionmiddleware.GRPCServer.
func (g *Guard) GetGRPCServerOptions(context.Context) ([]grpc.ServerOption, error) {
	option, err := buildGRPCServerOption(g.limits)
	if err != nil {
		return nil, err
	}
	return []grpc.ServerOption{option}, nil
}

type guardCodec struct {
	delegate    func() encoding.CodecV2
	limits      limits
	shouldGuard func(any) bool
}

var _ encoding.CodecV2 = (*guardCodec)(nil)

func (c *guardCodec) Name() string {
	return c.delegate().Name()
}

func (c *guardCodec) Marshal(value any) (mem.BufferSlice, error) {
	return c.delegate().Marshal(value)
}

func (c *guardCodec) Unmarshal(data mem.BufferSlice, value any) error {
	if c.shouldGuard(value) {
		buffer := data.MaterializeToBuffer(mem.DefaultBufferPool())
		err := validateProtobuf(buffer.ReadOnlyData(), c.limits)
		buffer.Free()
		if err != nil {
			return err
		}
	}
	return c.delegate().Unmarshal(data, value)
}

func isTraceExportRequest(value any) bool {
	typeOfValue := reflect.TypeOf(value)
	if typeOfValue == nil || typeOfValue.Kind() != reflect.Pointer {
		return false
	}
	element := typeOfValue.Elem()
	return element.PkgPath() == pdataInternalPackage && element.Name() == traceRequestTypeName
}
