// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
)

var (
	errMaxNodes         = errors.New("OTLP trace request exceeds the structural allocation budget")
	errMaxResourceSpans = errors.New("OTLP trace request exceeds the resource spans budget")
	errMaxScopeSpans    = errors.New("OTLP trace request exceeds the scope spans budget")
	errMaxSpans         = errors.New("OTLP trace request exceeds the span budget")
	errMaxEvents        = errors.New("OTLP trace request exceeds the span event budget")
	errMaxLinks         = errors.New("OTLP trace request exceeds the span link budget")
	errMaxDepth         = errors.New("OTLP trace request exceeds the maximum nesting depth")
)

type messageKind uint8

const (
	messageExportRequest messageKind = iota
	messageResourceSpans
	messageResource
	messageScopeSpans
	messageInstrumentationScope
	messageSpan
	messageSpanEvent
	messageSpanLink
	messageStatus
	messageKeyValue
	messageAnyValue
	messageArrayValue
	messageKeyValueList
	messageEntityRef
)

type budget struct {
	limits        limits
	nodes         int
	resourceSpans int
	scopeSpans    int
	spans         int
	events        int
	links         int
}

func (b *budget) consumeMessage(kind messageKind, depth int) error {
	if depth > b.limits.maxDepth {
		return errMaxDepth
	}
	switch kind {
	case messageResourceSpans:
		b.resourceSpans++
		if b.resourceSpans > b.limits.maxResourceSpans {
			return errMaxResourceSpans
		}
	case messageScopeSpans:
		b.scopeSpans++
		if b.scopeSpans > b.limits.maxScopeSpans {
			return errMaxScopeSpans
		}
	case messageSpan:
		b.spans++
		if b.spans > b.limits.maxSpans {
			return errMaxSpans
		}
	case messageSpanEvent:
		b.events++
		if b.events > b.limits.maxEvents {
			return errMaxEvents
		}
	case messageSpanLink:
		b.links++
		if b.links > b.limits.maxLinks {
			return errMaxLinks
		}
	default:
	}

	// Resource, InstrumentationScope, and Status are embedded values in pdata;
	// seeing their containing field does not allocate another Go object.
	if kind == messageResource || kind == messageInstrumentationScope || kind == messageStatus {
		return nil
	}
	return b.consumeAllocation()
}

func (b *budget) consumeAllocation() error {
	b.nodes++
	if b.nodes > b.limits.maxNodes {
		return errMaxNodes
	}
	return nil
}

func validateProtobuf(data []byte, limits limits) error {
	if err := validateLimits(limits); err != nil {
		return err
	}
	return walkProtobuf(data, messageExportRequest, &budget{limits: limits}, 1)
}

func validateLimits(limits limits) error {
	values := map[string]int{
		"max nodes":          limits.maxNodes,
		"max resource spans": limits.maxResourceSpans,
		"max scope spans":    limits.maxScopeSpans,
		"max spans":          limits.maxSpans,
		"max events":         limits.maxEvents,
		"max links":          limits.maxLinks,
		"max depth":          limits.maxDepth,
	}
	for name, value := range values {
		if value <= 0 {
			return fmt.Errorf("%s must be positive, got %d", name, value)
		}
	}
	return nil
}

func walkProtobuf(data []byte, kind messageKind, budget *budget, depth int) error {
	if err := budget.consumeMessage(kind, depth); err != nil {
		return err
	}

	var seen fieldSet
	for len(data) > 0 {
		number, wireType, tagLen := protowire.ConsumeTag(data)
		if tagLen < 0 {
			return malformedProtobuf(tagLen)
		}
		data = data[tagLen:]

		if seen.observe(kind, number) {
			if err := budget.consumeAllocation(); err != nil {
				return err
			}
		}

		if childKind, ok := protobufChild(kind, number); ok {
			if wireType != protowire.BytesType {
				return fmt.Errorf("malformed OTLP protobuf payload: field %d has wire type %d, want %d", number, wireType, protowire.BytesType)
			}
			child, fieldLen := protowire.ConsumeBytes(data)
			if fieldLen < 0 {
				return malformedProtobuf(fieldLen)
			}
			if kind == messageAnyValue {
				if err := budget.consumeAllocation(); err != nil {
					return err
				}
			}
			if err := walkProtobuf(child, childKind, budget, depth+1); err != nil {
				return err
			}
			data = data[fieldLen:]
			continue
		}

		if wireType == protowire.StartGroupType {
			fieldLen, err := consumeUnknownGroup(data, number, depth+1, budget.limits.maxDepth)
			if err != nil {
				return err
			}
			data = data[fieldLen:]
			continue
		}
		if wireType == protowire.EndGroupType {
			return fmt.Errorf("malformed OTLP protobuf payload: unexpected end group field %d", number)
		}
		fieldLen := protowire.ConsumeFieldValue(number, wireType, data)
		if fieldLen < 0 {
			return malformedProtobuf(fieldLen)
		}
		if protobufAllocation(kind, number, wireType) {
			if err := budget.consumeAllocation(); err != nil {
				return err
			}
		}
		data = data[fieldLen:]
	}
	return nil
}

func consumeUnknownGroup(data []byte, groupNumber protowire.Number, depth, maxDepth int) (int, error) {
	if depth > maxDepth {
		return 0, errMaxDepth
	}
	originalLength := len(data)
	for len(data) > 0 {
		number, wireType, tagLen := protowire.ConsumeTag(data)
		if tagLen < 0 {
			return 0, malformedProtobuf(tagLen)
		}
		data = data[tagLen:]
		switch wireType {
		case protowire.StartGroupType:
			fieldLen, err := consumeUnknownGroup(data, number, depth+1, maxDepth)
			if err != nil {
				return 0, err
			}
			data = data[fieldLen:]
		case protowire.EndGroupType:
			if number != groupNumber {
				return 0, fmt.Errorf("malformed OTLP protobuf payload: end group field %d does not match start field %d", number, groupNumber)
			}
			return originalLength - len(data), nil
		default:
			fieldLen := protowire.ConsumeFieldValue(number, wireType, data)
			if fieldLen < 0 {
				return 0, malformedProtobuf(fieldLen)
			}
			data = data[fieldLen:]
		}
	}
	return 0, malformedProtobuf(-1)
}

func protobufAllocation(parent messageKind, field protowire.Number, wireType protowire.Type) bool {
	if parent == messageEntityRef && (field == 3 || field == 4) {
		return wireType == protowire.BytesType
	}
	if parent != messageAnyValue {
		return false
	}
	switch field {
	case 1, 7:
		return wireType == protowire.BytesType
	case 2, 3, 8:
		return wireType == protowire.VarintType
	case 4:
		return wireType == protowire.Fixed64Type
	}
	return false
}

func malformedProtobuf(parseCode int) error {
	return fmt.Errorf("malformed OTLP protobuf payload: %w", protowire.ParseError(parseCode))
}

func isLimitError(err error) bool {
	return errors.Is(err, errMaxNodes) ||
		errors.Is(err, errMaxResourceSpans) ||
		errors.Is(err, errMaxScopeSpans) ||
		errors.Is(err, errMaxSpans) ||
		errors.Is(err, errMaxEvents) ||
		errors.Is(err, errMaxLinks) ||
		errors.Is(err, errMaxDepth)
}

func protobufChild(parent messageKind, field protowire.Number) (messageKind, bool) {
	if (parent == messageInstrumentationScope && field == 3) ||
		(parent == messageKeyValueList && field == 1) {
		return messageKeyValue, true
	}
	switch parent {
	case messageExportRequest:
		if field == 1 {
			return messageResourceSpans, true
		}
	case messageResourceSpans:
		switch field {
		case 1:
			return messageResource, true
		case 2, 1000:
			return messageScopeSpans, true
		}
	case messageResource:
		switch field {
		case 1:
			return messageKeyValue, true
		case 3:
			return messageEntityRef, true
		}
	case messageScopeSpans:
		switch field {
		case 1:
			return messageInstrumentationScope, true
		case 2:
			return messageSpan, true
		}
	case messageSpan:
		switch field {
		case 9:
			return messageKeyValue, true
		case 11:
			return messageSpanEvent, true
		case 13:
			return messageSpanLink, true
		case 15:
			return messageStatus, true
		}
	case messageSpanEvent:
		if field == 3 {
			return messageKeyValue, true
		}
	case messageSpanLink:
		if field == 4 {
			return messageKeyValue, true
		}
	case messageKeyValue:
		if field == 2 {
			return messageAnyValue, true
		}
	case messageAnyValue:
		switch field {
		case 5:
			return messageArrayValue, true
		case 6:
			return messageKeyValueList, true
		}
	case messageArrayValue:
		if field == 1 {
			return messageAnyValue, true
		}
	default:
	}
	return 0, false
}
