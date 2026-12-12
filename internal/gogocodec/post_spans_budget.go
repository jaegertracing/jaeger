// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package gogocodec

import (
	"errors"
	"fmt"

	"go.opentelemetry.io/collector/featuregate"
	"google.golang.org/protobuf/encoding/protowire"
)

var boundPostSpansDecodingGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.receiver.jaeger.boundPostSpansDecoding",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription(
		"When enabled (the default), a Jaeger gRPC PostSpans request with more than "+
			"10,000 spans or 262,144 spans, references, tags, logs, log fields and "+
			"warnings in total is rejected before it is decoded. Disable the gate to "+
			"decode requests of any size, as before.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/pull/10448"),
)

// The element limit is 4 MiB (the default gRPC max receive size) / 16 bytes, about the
// wire size of a short tag or log field, so legitimate batches that fit the default
// message size pass, while 2-byte empty elements that each decode into a ~120-byte
// struct cannot allocate more than ~30 MiB per request.
const (
	maxPostSpansRequestSpans    = 10_000
	maxPostSpansRequestElements = 4 * 1024 * 1024 / 16
)

var errPostSpansRequestTooLarge = errors.New("Jaeger PostSpans request exceeds safe decoding limits")

type postSpansBudget struct {
	spansRemaining    int
	elementsRemaining int
	maxSpans          int
	maxElements       int
	batchProcessSeen  bool
}

func validatePostSpansRequest(data []byte) error {
	return validatePostSpansRequestWithLimits(
		data,
		maxPostSpansRequestSpans,
		maxPostSpansRequestElements,
	)
}

func validatePostSpansRequestWithLimits(data []byte, maxSpans, maxElements int) error {
	budget := postSpansBudget{
		spansRemaining:    maxSpans,
		elementsRemaining: maxElements,
		maxSpans:          maxSpans,
		maxElements:       maxElements,
	}
	if err := budget.scanRequest(data); err != nil {
		return fmt.Errorf("validate Jaeger PostSpans request: %w", err)
	}
	return nil
}

func (b *postSpansBudget) consumeSpan() error {
	if b.spansRemaining == 0 {
		return fmt.Errorf("%w: more than %d spans", errPostSpansRequestTooLarge, b.maxSpans)
	}
	b.spansRemaining--
	return b.consumeElement()
}

func (b *postSpansBudget) consumeElement() error {
	if b.elementsRemaining == 0 {
		return fmt.Errorf("%w: more than %d allocation-bearing elements", errPostSpansRequestTooLarge, b.maxElements)
	}
	b.elementsRemaining--
	return nil
}

func (b *postSpansBudget) scanRequest(data []byte) error {
	return scanWireMessage(data, func(field protowire.Number, value []byte) error {
		if field == 1 { // PostSpansRequest.batch
			return b.scanBatch(value)
		}
		return nil
	})
}

func (b *postSpansBudget) scanBatch(data []byte) error {
	return scanWireMessage(data, func(field protowire.Number, value []byte) error {
		switch field {
		case 1: // Batch.spans
			if err := b.consumeSpan(); err != nil {
				return err
			}
			return b.scanSpan(value)
		case 2: // Batch.process
			if !b.batchProcessSeen {
				if err := b.consumeElement(); err != nil {
					return err
				}
				b.batchProcessSeen = true
			}
			return b.scanProcess(value)
		default:
			return nil
		}
	})
}

func (b *postSpansBudget) scanSpan(data []byte) error {
	processSeen := false
	return scanWireMessage(data, func(field protowire.Number, value []byte) error {
		switch field {
		case 4, 8, 12: // Span.references, Span.tags, Span.warnings
			return b.consumeElement()
		case 9: // Span.logs
			if err := b.consumeElement(); err != nil {
				return err
			}
			return b.scanLog(value)
		case 10: // Span.process
			if !processSeen {
				if err := b.consumeElement(); err != nil {
					return err
				}
				processSeen = true
			}
			return b.scanProcess(value)
		default:
			return nil
		}
	})
}

func (b *postSpansBudget) scanProcess(data []byte) error {
	return scanWireMessage(data, func(field protowire.Number, _ []byte) error {
		if field == 2 { // Process.tags
			return b.consumeElement()
		}
		return nil
	})
}

func (b *postSpansBudget) scanLog(data []byte) error {
	return scanWireMessage(data, func(field protowire.Number, _ []byte) error {
		if field == 2 { // Log.fields
			return b.consumeElement()
		}
		return nil
	})
}

func scanWireMessage(data []byte, visitBytesField func(protowire.Number, []byte) error) error {
	for len(data) > 0 {
		field, wireType, tagLen := protowire.ConsumeTag(data)
		if tagLen < 0 {
			return protowire.ParseError(tagLen)
		}
		data = data[tagLen:]

		if wireType == protowire.StartGroupType {
			fieldLen, err := consumeWireGroup(data)
			if err != nil {
				return err
			}
			data = data[fieldLen:]
			continue
		}
		if wireType == protowire.EndGroupType {
			return errors.New("unexpected protobuf end group")
		}
		if wireType == protowire.BytesType {
			value, fieldLen := protowire.ConsumeBytes(data)
			if fieldLen < 0 {
				return protowire.ParseError(fieldLen)
			}
			if err := visitBytesField(field, value); err != nil {
				return err
			}
			data = data[fieldLen:]
			continue
		}

		fieldLen := protowire.ConsumeFieldValue(field, wireType, data)
		if fieldLen < 0 {
			return protowire.ParseError(fieldLen)
		}
		data = data[fieldLen:]
	}
	return nil
}

func consumeWireGroup(data []byte) (int, error) {
	remaining := data
	depth := 1
	for len(remaining) > 0 {
		field, wireType, tagLen := protowire.ConsumeTag(remaining)
		if tagLen < 0 {
			return 0, protowire.ParseError(tagLen)
		}
		remaining = remaining[tagLen:]

		switch wireType {
		case protowire.StartGroupType:
			depth++
		case protowire.EndGroupType:
			depth--
			if depth == 0 {
				return len(data) - len(remaining), nil
			}
		default:
			fieldLen := protowire.ConsumeFieldValue(field, wireType, remaining)
			if fieldLen < 0 {
				return 0, protowire.ParseError(fieldLen)
			}
			remaining = remaining[fieldLen:]
		}
	}
	return 0, errors.New("unterminated protobuf group")
}
