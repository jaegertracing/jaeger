// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package sanitizer

import (
	"fmt"
	"unicode/utf8"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

const (
	invalidEventName     = "invalid-event-name"
	invalidSpanName      = "invalid-span-name"
	invalidStatusMessage = "invalid-status-message"
	invalidTagKey        = "invalid-tag-key"
)

// NewUTF8Sanitizer returns a sanitizer function that performs the following sanitizations
// on the trace data:
//   - Checks all resource, scope, span, event, and link attributes to ensure that the keys are valid UTF-8 strings
//     and all string typed values are valid UTF-8 strings. If any keys or values are invalid,
//     they are replaced with a valid UTF-8 string containing debugging data related to the invalidations.
//   - Explicitly checks that all span names, event names, and status messages are valid UTF-8 strings.
//     If they are not, they are replaced with valid UTF-8 strings and debugging information is put into
//     the attributes of the corresponding span or event.
func NewUTF8Sanitizer() Func {
	return sanitizeUTF8
}

func sanitizeUTF8(traces ptrace.Traces) ptrace.Traces {
	if !tracesNeedUTF8Sanitization(traces) {
		return traces
	}

	var workingTraces ptrace.Traces

	if traces.IsReadOnly() {
		workingTraces = ptrace.NewTraces()
		traces.CopyTo(workingTraces)
	} else {
		workingTraces = traces
	}

	workingResourceSpans := workingTraces.ResourceSpans()
	for i := 0; i < workingResourceSpans.Len(); i++ {
		resourceSpan := workingResourceSpans.At(i)
		sanitizeAttributes(resourceSpan.Resource().Attributes())

		scopeSpans := resourceSpan.ScopeSpans()
		for j := 0; j < scopeSpans.Len(); j++ {
			scopeSpan := scopeSpans.At(j)
			sanitizeAttributes(scopeSpan.Scope().Attributes())

			spans := scopeSpan.Spans()

			for k := 0; k < spans.Len(); k++ {
				span := spans.At(k)

				if !utf8.ValidString(span.Name()) {
					preserveInvalidString(span.Attributes(), invalidSpanName, span.Name())
					span.SetName(invalidSpanName)
				}

				if !utf8.ValidString(span.Status().Message()) {
					preserveInvalidString(span.Attributes(), invalidStatusMessage, span.Status().Message())
					span.Status().SetMessage(invalidStatusMessage)
				}

				sanitizeAttributes(span.Attributes())

				events := span.Events()
				for l := 0; l < events.Len(); l++ {
					event := events.At(l)
					if !utf8.ValidString(event.Name()) {
						preserveInvalidString(event.Attributes(), invalidEventName, event.Name())
						event.SetName(invalidEventName)
					}
					sanitizeAttributes(event.Attributes())
				}

				links := span.Links()
				for l := 0; l < links.Len(); l++ {
					sanitizeAttributes(links.At(l).Attributes())
				}
			}
		}
	}

	return workingTraces
}

func tracesNeedUTF8Sanitization(traces ptrace.Traces) bool {
	for _, resourceSpan := range traces.ResourceSpans().All() {
		if attributesNeedUTF8Sanitization(resourceSpan.Resource().Attributes()) {
			return true
		}

		for _, scopeSpan := range resourceSpan.ScopeSpans().All() {
			if attributesNeedUTF8Sanitization(scopeSpan.Scope().Attributes()) {
				return true
			}

			for _, span := range scopeSpan.Spans().All() {
				if !utf8.ValidString(span.Name()) ||
					!utf8.ValidString(span.Status().Message()) ||
					attributesNeedUTF8Sanitization(span.Attributes()) {
					return true
				}

				for _, event := range span.Events().All() {
					if !utf8.ValidString(event.Name()) || attributesNeedUTF8Sanitization(event.Attributes()) {
						return true
					}
				}

				for _, link := range span.Links().All() {
					if attributesNeedUTF8Sanitization(link.Attributes()) {
						return true
					}
				}
			}
		}
	}
	return false
}

func attributesNeedUTF8Sanitization(attributes pcommon.Map) bool {
	needsSanitization := false
	for k, v := range attributes.All() {
		if !utf8.ValidString(k) {
			needsSanitization = true
			break
		}
		if v.Type() == pcommon.ValueTypeStr && !utf8.ValidString(v.Str()) {
			needsSanitization = true
			break
		}
	}
	return needsSanitization
}

func preserveInvalidString(attributes pcommon.Map, key, value string) {
	newVal := attributes.PutEmptyBytes(unusedKey(attributeKeys(attributes), key))
	newVal.Append([]byte(value)...)
}

// attributeKeys returns the set of keys in attributes. Key generators check candidates against it
// rather than with attributes.Get, which scans the map, so many colliding keys stay linear.
func attributeKeys(attributes pcommon.Map) map[string]struct{} {
	keys := make(map[string]struct{}, attributes.Len())
	for k := range attributes.All() {
		keys[k] = struct{}{}
	}
	return keys
}

// unusedKey returns key, or key with the smallest numeric suffix that is not in keys,
// so that the debugging copy of an invalid string never replaces an attribute the sender set.
func unusedKey(keys map[string]struct{}, key string) string {
	if _, exists := keys[key]; !exists {
		return key
	}
	for i := 1; ; i++ {
		candidate := fmt.Sprintf("%s-%d", key, i)
		if _, exists := keys[candidate]; !exists {
			return candidate
		}
	}
}

func sanitizeAttributes(attributes pcommon.Map) {
	// collect invalid keys during iteration to avoid changing the keys of the map
	// while iterating over the map using Range
	invalidKeys := make(map[string]pcommon.Value)

	attributes.Range(func(k string, v pcommon.Value) bool {
		if !utf8.ValidString(k) {
			invalidKeys[k] = v
		}

		if v.Type() == pcommon.ValueTypeStr && !utf8.ValidString(v.Str()) {
			sanitized := []byte(v.Str())
			v.SetEmptyBytes().Append(sanitized...)
		}
		return true
	})

	if len(invalidKeys) == 0 {
		return
	}

	keys := attributeKeys(attributes)
	i := 1
	for k, v := range invalidKeys {
		sanitized := []byte(k + ":")
		switch v.Type() {
		case pcommon.ValueTypeBytes:
			sanitized = append(sanitized, v.Bytes().AsRaw()...)
		default:
			sanitized = append(sanitized, []byte(v.AsString())...)
		}

		newKey := fmt.Sprintf("%s-%d", invalidTagKey, i)
		for _, exists := keys[newKey]; exists; _, exists = keys[newKey] {
			i++
			newKey = fmt.Sprintf("%s-%d", invalidTagKey, i)
		}
		newVal := attributes.PutEmptyBytes(newKey)
		newVal.Append(sanitized...)
		keys[newKey] = struct{}{}
		i++
	}
	attributes.RemoveIf(func(k string, _ pcommon.Value) bool {
		_, invalid := invalidKeys[k]
		return invalid
	})
}
