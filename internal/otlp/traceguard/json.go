// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

func validateJSON(data []byte, limits limits) error {
	if err := validateLimits(limits); err != nil {
		return err
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := walkJSONMessage(decoder, messageExportRequest, &jsonBudget{budget: budget{limits: limits}}, 1); err != nil {
		return err
	}
	if token, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err != nil {
			return malformedJSON(err)
		}
		return fmt.Errorf("malformed OTLP JSON payload: unexpected trailing token %v", token)
	}
	return nil
}

// jsonBudget carries a buffer reused by every skipped value so that skipping
// does not allocate per value.
type jsonBudget struct {
	budget
	skipped json.RawMessage
}

func walkJSONMessage(decoder *json.Decoder, kind messageKind, budget *jsonBudget, depth int) error {
	if err := budget.consumeMessage(kind, depth); err != nil {
		return err
	}

	token, err := decoder.Token()
	if err != nil {
		return malformedJSON(err)
	}
	// pdata's generated JSON decoder accepts null for message values, including
	// repeated elements that it appends before decoding. Such an element still
	// consumes the node budget above.
	if token == nil {
		return nil
	}
	if token != json.Delim('{') {
		return fmt.Errorf("malformed OTLP JSON payload: expected message object, got %v", token)
	}

	for decoder.More() {
		nameToken, err := decoder.Token()
		if err != nil {
			return malformedJSON(err)
		}
		name, ok := nameToken.(string)
		if !ok {
			return fmt.Errorf("malformed OTLP JSON payload: expected object field name, got %v", nameToken)
		}

		child, repeated, ok := jsonChild(kind, name)
		if !ok {
			if jsonAllocationArray(kind, name) {
				if err := walkJSONAllocationArray(decoder, budget, depth); err != nil {
					return err
				}
				continue
			}
			if err := skipJSONValue(decoder, budget, depth); err != nil {
				return err
			}
			if jsonAllocation(kind, name) {
				if err := budget.consumeAllocation(); err != nil {
					return err
				}
			}
			continue
		}

		if kind == messageAnyValue {
			if err := budget.consumeAllocation(); err != nil {
				return err
			}
		}
		if repeated {
			if err := walkJSONArray(decoder, child, budget, depth+1); err != nil {
				return err
			}
			continue
		}
		if err := walkJSONMessage(decoder, child, budget, depth+1); err != nil {
			return err
		}
	}

	closing, err := decoder.Token()
	if err != nil {
		return malformedJSON(err)
	}
	if closing != json.Delim('}') {
		return fmt.Errorf("malformed OTLP JSON payload: expected end of message object, got %v", closing)
	}
	return nil
}

func walkJSONAllocationArray(decoder *json.Decoder, budget *jsonBudget, depth int) error {
	token, err := decoder.Token()
	if err != nil {
		return malformedJSON(err)
	}
	if token == nil {
		return nil
	}
	if token != json.Delim('[') {
		return fmt.Errorf("malformed OTLP JSON payload: expected scalar array, got %v", token)
	}
	for decoder.More() {
		if err := skipJSONValue(decoder, budget, depth); err != nil {
			return err
		}
		if err := budget.consumeAllocation(); err != nil {
			return err
		}
	}
	closing, err := decoder.Token()
	if err != nil {
		return malformedJSON(err)
	}
	if closing != json.Delim(']') {
		return fmt.Errorf("malformed OTLP JSON payload: expected end of scalar array, got %v", closing)
	}
	return nil
}

func walkJSONArray(decoder *json.Decoder, child messageKind, budget *jsonBudget, depth int) error {
	token, err := decoder.Token()
	if err != nil {
		return malformedJSON(err)
	}
	if token == nil {
		return nil
	}
	if token != json.Delim('[') {
		return fmt.Errorf("malformed OTLP JSON payload: expected message array, got %v", token)
	}
	for decoder.More() {
		if err := walkJSONMessage(decoder, child, budget, depth); err != nil {
			return err
		}
	}
	closing, err := decoder.Token()
	if err != nil {
		return malformedJSON(err)
	}
	if closing != json.Delim(']') {
		return fmt.Errorf("malformed OTLP JSON payload: expected end of message array, got %v", closing)
	}
	return nil
}

// skipJSONValue consumes an unknown or scalar value without materializing its
// tokens, then checks its nesting against the guard's depth limit.
func skipJSONValue(decoder *json.Decoder, budget *jsonBudget, baseDepth int) error {
	if err := decoder.Decode(&budget.skipped); err != nil {
		return malformedJSON(err)
	}
	return checkJSONDepth(budget.skipped, baseDepth, budget.limits.maxDepth)
}

// checkJSONDepth expects syntactically valid JSON.
func checkJSONDepth(value []byte, baseDepth, maxDepth int) error {
	nesting := 0
	inString := false
	escaped := false
	for _, c := range value {
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			default:
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			nesting++
			if baseDepth+nesting > maxDepth {
				return errMaxDepth
			}
		case '}', ']':
			nesting--
		default:
		}
	}
	return nil
}

func malformedJSON(err error) error {
	return fmt.Errorf("malformed OTLP JSON payload: %w", err)
}

func jsonAllocation(parent messageKind, field string) bool {
	if parent != messageAnyValue {
		return false
	}
	switch field {
	case "stringValue", "string_value",
		"boolValue", "bool_value",
		"intValue", "int_value",
		"doubleValue", "double_value",
		"bytesValue", "bytes_value",
		"stringValueStrindex", "string_value_strindex":
		return true
	}
	return false
}

func jsonAllocationArray(parent messageKind, field string) bool {
	return parent == messageEntityRef && (field == "idKeys" || field == "id_keys" ||
		field == "descriptionKeys" || field == "description_keys")
}

func jsonChild(parent messageKind, field string) (kind messageKind, repeated bool, ok bool) {
	if (parent == messageInstrumentationScope && field == "attributes") ||
		(parent == messageKeyValueList && field == "values") {
		return messageKeyValue, true, true
	}
	switch parent {
	case messageExportRequest:
		if field == "resourceSpans" || field == "resource_spans" {
			return messageResourceSpans, true, true
		}
	case messageResourceSpans:
		switch field {
		case "resource":
			return messageResource, false, true
		case "scopeSpans", "scope_spans", "deprecatedScopeSpans", "deprecated_scope_spans":
			return messageScopeSpans, true, true
		}
	case messageResource:
		switch field {
		case "attributes":
			return messageKeyValue, true, true
		case "entityRefs", "entity_refs":
			return messageEntityRef, true, true
		}
	case messageScopeSpans:
		switch field {
		case "scope":
			return messageInstrumentationScope, false, true
		case "spans":
			return messageSpan, true, true
		}
	case messageSpan:
		switch field {
		case "attributes":
			return messageKeyValue, true, true
		case "events":
			return messageSpanEvent, true, true
		case "links":
			return messageSpanLink, true, true
		case "status":
			return messageStatus, false, true
		}
	case messageSpanEvent, messageSpanLink:
		if field == "attributes" {
			return messageKeyValue, true, true
		}
	case messageKeyValue:
		if field == "value" {
			return messageAnyValue, false, true
		}
	case messageAnyValue:
		switch field {
		case "arrayValue", "array_value":
			return messageArrayValue, false, true
		case "kvlistValue", "kvlist_value":
			return messageKeyValueList, false, true
		}
	case messageArrayValue:
		if field == "values" {
			return messageAnyValue, true, true
		}
	default:
	}
	return 0, false, false
}
