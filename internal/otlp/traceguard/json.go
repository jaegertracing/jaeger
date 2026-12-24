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
		return unexpectedJSONToken(token, "end of input")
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
		return unexpectedJSONToken(token, "message object")
	}

	var seen, seenRepeated fieldSet
	for decoder.More() {
		nameToken, err := decoder.Token()
		if err != nil {
			return malformedJSON(err)
		}
		name, ok := nameToken.(string)
		if !ok {
			return unexpectedJSONToken(nameToken, "object field name")
		}
		singular, repeatedSingular := seen.observeJSON(kind, name)
		if repeatedSingular {
			if err := budget.consumeAllocation(); err != nil {
				return err
			}
		}
		// pdata allocates the name of every repeated field occurrence, even
		// when its array is empty and adds no elements.
		if seenRepeated.observeRepeatedJSON(kind, name) {
			if err := budget.consumeAllocation(); err != nil {
				return err
			}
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
			// pdata allocates the name of every unknown field it skips.
			if jsonAllocation(kind, name) || !singular {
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
		return unexpectedJSONToken(closing, "end of message object")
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
		return unexpectedJSONToken(token, "scalar array")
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
		return unexpectedJSONToken(closing, "end of scalar array")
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
		return unexpectedJSONToken(token, "message array")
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
		return unexpectedJSONToken(closing, "end of message array")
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

// errMalformedJSON is the root of every JSON syntax error. Error messages never
// include decoded values, so a rejected request is not echoed back to the
// client.
var errMalformedJSON = errors.New("malformed OTLP JSON payload")

// malformedJSON reports a decoder error without its message, which can quote
// input bytes.
func malformedJSON(err error) error {
	var syntaxError *json.SyntaxError
	switch {
	case errors.As(err, &syntaxError):
		return fmt.Errorf("%w: syntax error at offset %d", errMalformedJSON, syntaxError.Offset)
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return fmt.Errorf("%w: unexpected end of input", errMalformedJSON)
	default:
		return fmt.Errorf("%w: invalid JSON", errMalformedJSON)
	}
}

func unexpectedJSONToken(token json.Token, expected string) error {
	return fmt.Errorf("%w: unexpected %s, expected %s", errMalformedJSON, jsonTokenKind(token), expected)
}

// jsonTokenKind names the type of token without its value.
func jsonTokenKind(token json.Token) string {
	switch value := token.(type) {
	case json.Delim:
		switch value {
		case '{':
			return "start of object"
		case '}':
			return "end of object"
		case '[':
			return "start of array"
		case ']':
			return "end of array"
		default:
			return "delimiter"
		}
	case string:
		return "string"
	case json.Number, float64:
		return "number"
	case bool:
		return "boolean"
	case nil:
		return "null"
	default:
		return "token"
	}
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
