// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
)

var (
	errMaxElements      = errors.New("OTLP trace request exceeds the total element budget")
	errMaxResourceSpans = errors.New("OTLP trace request exceeds the resource spans budget")
	errMaxScopeSpans    = errors.New("OTLP trace request exceeds the scope spans budget")
	errMaxSpans         = errors.New("OTLP trace request exceeds the span budget")
	errMaxEvents        = errors.New("OTLP trace request exceeds the span event budget")
	errMaxLinks         = errors.New("OTLP trace request exceeds the span link budget")
	errMaxDepth         = errors.New("OTLP trace request exceeds the maximum nesting depth")
)

type budget struct {
	limits        limits
	elements      int
	resourceSpans int
	scopeSpans    int
	spans         int
	events        int
	links         int
}

// consumeMessage checks the limits that depend on the kind of a message.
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
	return nil
}

func (b *budget) consumeElement() error {
	b.elements++
	if b.elements > b.limits.maxElements {
		return errMaxElements
	}
	return nil
}

// childDepth returns the depth of a message inside a parent at the given depth.
// pdata counts the depth of an attribute from the attribute itself.
func childDepth(parent, child messageKind, depth int) int {
	if child == messageKeyValue && parent != messageKeyValueList {
		return 1
	}
	return depth + 1
}

func validateProtobuf(data []byte, limits limits) error {
	return walkProtobuf(data, messageExportRequest, &budget{limits: limits}, 1)
}

func walkProtobuf(data []byte, kind messageKind, budget *budget, depth int) error {
	if err := budget.consumeMessage(kind, depth); err != nil {
		return err
	}

	var seen uint64 // the fields that this message has had
	for len(data) > 0 {
		number, wireType, tagLen := protowire.ConsumeTag(data)
		if tagLen < 0 {
			return malformedProtobuf(tagLen)
		}
		data = data[tagLen:]

		child := notMessage
		if field, ok := fieldsByNumber[kind][number]; ok {
			// pdata decodes every occurrence of a field that is not repeated, and
			// can allocate for each one.
			if field.repeated || seen&field.bit != 0 {
				if err := budget.consumeElement(); err != nil {
					return err
				}
			}
			seen |= field.bit
			child = field.child
		}

		if child != notMessage {
			if wireType != protowire.BytesType {
				return fmt.Errorf("malformed OTLP protobuf payload: field %d has wire type %d, want %d", number, wireType, protowire.BytesType)
			}
			message, fieldLen := protowire.ConsumeBytes(data)
			if fieldLen < 0 {
				return malformedProtobuf(fieldLen)
			}
			if err := walkProtobuf(message, child, budget, childDepth(kind, child, depth)); err != nil {
				return err
			}
			data = data[fieldLen:]
			continue
		}

		// OTLP defines no groups. pdata ends an unknown group at its first field
		// that is not a group itself, and decodes the rest of it as fields of this
		// message. Skipping the group here would leave those fields uncounted.
		if wireType == protowire.StartGroupType || wireType == protowire.EndGroupType {
			return fmt.Errorf("malformed OTLP protobuf payload: unexpected group field %d", number)
		}
		fieldLen := protowire.ConsumeFieldValue(number, wireType, data)
		if fieldLen < 0 {
			return malformedProtobuf(fieldLen)
		}
		data = data[fieldLen:]
	}
	return nil
}

func malformedProtobuf(parseCode int) error {
	return fmt.Errorf("malformed OTLP protobuf payload: %w", protowire.ParseError(parseCode))
}

func isLimitError(err error) bool {
	return errors.Is(err, errMaxElements) ||
		errors.Is(err, errMaxResourceSpans) ||
		errors.Is(err, errMaxScopeSpans) ||
		errors.Is(err, errMaxSpans) ||
		errors.Is(err, errMaxEvents) ||
		errors.Is(err, errMaxLinks) ||
		errors.Is(err, errMaxDepth)
}
