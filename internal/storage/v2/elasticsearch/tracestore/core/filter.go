// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	esquery "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/query"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
	conventions "github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

const (
	// eventNameKey is the logs.fields key the write path stores a span event's name under
	// (spanEventsToDbSpanLogs), which is what makes the event.name built-in field readable.
	eventNameKey = "event"

	// traceStateTag is the tag key the write path stores W3C trace state under (to_dbmodel.go).
	traceStateTag = "w3c.tracestate"

	// tagTypeField is the nested tag field holding dbmodel.ValueType.
	tagTypeField = "type"
)

// eventNameAsAttribute reads event.name as the logs.fields entry it is stored in, so the
// built-in field and an event attribute share one lowering.
var (
	eventNameAsAttribute = reference{
		name:      eventNameKey,
		level:     expression.LevelEvent,
		attribute: true,
	}
	statusMessageAsAttribute = reference{
		name:      conventions.OtelStatusDescription,
		level:     expression.LevelSpan,
		attribute: true,
	}
	statusCodeAsAttribute = reference{
		name:      conventions.OtelStatusCode,
		level:     expression.LevelSpan,
		attribute: true,
	}
	traceStateAsAttribute = reference{
		name:      traceStateTag,
		level:     expression.LevelSpan,
		attribute: true,
	}
)

// reference is what a lowering needs to know about a reference term: the level it names, the key or
// field name under it, and whether it is an attribute. The AST has a distinct type per kind
// (RFC 0005 §5.1); reading one into this shape once keeps every lowering below from switching on
// the term type again.
type reference struct {
	name      string
	level     expression.Level
	attribute bool
}

// asReference reads a term that names a value on the span. A collection reference is not one: it is
// only ever the first argument of `some`, which this reader does not serve.
func asReference(term expression.Expression) (reference, bool) {
	switch ref := term.(type) {
	case *expression.AttributeRef:
		if ref != nil {
			return reference{name: ref.Key, level: ref.Level, attribute: true}, true
		}
	case *expression.FieldRef:
		if ref != nil {
			return reference{name: ref.Name, level: ref.Level}, true
		}
	default:
	}
	return reference{}, false
}

// isField reports whether the reference names one particular built-in field.
func (r reference) isField(level expression.Level, name string) bool {
	return !r.attribute && r.level == level && r.name == name
}

// attributeLocations is where a level's attributes live in a span document: the flattened
// object fields, whose leaf is the attribute key, and the nested key/value arrays. Both are
// searched because which of the two the write path produced depends on the tags-as-fields
// setting in force when the span was indexed, and that setting can change over the life of
// an index. Instrumentation-scope attributes are folded into the span's own tags and link
// attributes are not indexed at all, so neither level appears here (RFC 0005 §1.6).
var attributeLocations = map[expression.Level]attributeLocation{
	expression.LevelSpan: {
		object: []string{objectTagsField},
		nested: []string{nestedTagsField},
	},
	expression.LevelResource: {
		object: []string{objectProcessTagsField},
		nested: []string{nestedProcessTagsField},
	},
	expression.LevelEvent: {
		nested: []string{nestedLogFieldsField},
	},
	// An unqualified reference searches the span and resource levels (RFC 0005 §5.1). It
	// deliberately stops short of the event level that the legacy Tags search also covers:
	// the legacy field keeps its behavior, and the filter follows the documented contract.
	"": {
		object: objectTagFieldList,
		nested: []string{nestedTagsField, nestedProcessTagsField},
	},
}

type attributeLocation struct {
	object []string
	nested []string
}

// valueMatch builds the query matching a value held in one Elasticsearch field. An
// attribute lives in several fields at once, so the comparison is chosen from the operator
// once and then applied to each of them.
type valueMatch func(field string) esquery.Query

// FilterCapabilities declares the part of the RFC 0005 filter model this reader evaluates.
// It omits the scope and link levels, which the schema does not index separately,
// and the `some` quantifier, whose correlated matching over a span's events is not
// implemented yet. Which built-in fields are served is not declarable — a field name is
// indistinguishable from an attribute key — so buildFilterQuery refuses the ones this
// schema has no field for.
func FilterCapabilities() tracestore.FilterCapabilities {
	return tracestore.FilterCapabilities{
		Levels: []expression.Level{
			expression.LevelSpan,
			expression.LevelResource,
			expression.LevelEvent,
		},
		Operators: []expression.Operator{
			expression.OpAnd,
			expression.OpOr,
			expression.OpNot,
			expression.OpEq,
			expression.OpNe,
			expression.OpGt,
			expression.OpLt,
			expression.OpGte,
			expression.OpLte,
			expression.OpRegex,
			expression.OpExists,
			expression.OpIn,
			expression.OpNotIn,
		},
	}
}

// buildFilterQuery lowers a structured query filter (RFC 0005) into an Elasticsearch query.
// The boolean combinators become the bool query's must / should / must_not clauses, and a
// leaf comparison becomes a term, regexp, or range query over the fields the referenced
// value lives in. A predicate this schema cannot answer is refused rather than approximated,
// so a caller never reads a narrower answer as the whole one.
//
// The filter arrives already checked against FilterCapabilities when it comes through the
// query service, but a remote-storage client can reach this reader without that check, so
// every refusal is made here too rather than assumed.
func (s *SpanReader) buildFilterQuery(predicate *expression.Call) (esquery.Query, error) {
	switch predicate.Op {
	case expression.OpAnd, expression.OpOr:
		args, err := s.buildCombinedArgs(predicate)
		if err != nil {
			return nil, err
		}
		if predicate.Op == expression.OpAnd {
			return allOf(args), nil
		}
		return anyOf(args), nil

	case expression.OpNot:
		if len(predicate.Args) != 1 {
			return nil, errArity(predicate)
		}
		args, err := s.buildCombinedArgs(predicate)
		if err != nil {
			return nil, err
		}
		return esquery.NewBoolQuery().MustNot(args[0]), nil

	case expression.OpEq, expression.OpRegex,
		expression.OpGt, expression.OpLt, expression.OpGte, expression.OpLte:
		ref, value, err := refAndConstantArgs(predicate)
		if err != nil {
			return nil, err
		}
		return s.buildComparison(predicate.Op, ref, value)

	case expression.OpNe:
		ref, value, err := refAndConstantArgs(predicate)
		if err != nil {
			return nil, err
		}
		present, err := s.buildExists(ref)
		if err != nil {
			return nil, err
		}
		equal, err := s.buildComparison(expression.OpEq, ref, value)
		if err != nil {
			return nil, err
		}
		return holdsSomethingElse(present, equal), nil

	case expression.OpIn, expression.OpNotIn:
		return s.buildMembership(predicate)

	case expression.OpExists:
		ref, err := refArg(predicate)
		if err != nil {
			return nil, err
		}
		return s.buildExists(ref)

	default:
		return nil, fmt.Errorf("%w: it does not support the operator %q",
			tracestore.ErrFilterUnsupported, predicate.Op)
	}
}

// buildCombinedArgs lowers the arguments of a boolean combinator, each of which is itself a
// predicate rather than a value.
func (s *SpanReader) buildCombinedArgs(predicate *expression.Call) ([]esquery.Query, error) {
	if len(predicate.Args) == 0 {
		return nil, errArity(predicate)
	}
	queries := make([]esquery.Query, 0, len(predicate.Args))
	for _, arg := range predicate.Args {
		// A nil *expression.Call still asserts ok here, since the type it carries is right and
		// only the pointer is nil, so that has to be checked separately or buildFilterQuery
		// panics on predicate.Op below instead of this returning the refusal its own doc
		// comment promises: "every refusal is made here too rather than assumed."
		call, ok := arg.(*expression.Call)
		if !ok || call == nil {
			return nil, fmt.Errorf("%w: %q combines predicates, not values",
				tracestore.ErrFilterInvalid, predicate.Op)
		}
		query, err := s.buildFilterQuery(call)
		if err != nil {
			return nil, err
		}
		queries = append(queries, query)
	}
	return queries, nil
}

// buildMembership lowers `in` and `not_in` as the disjunction of equalities they stand for,
// so membership reaches every reference an equality does without a second lowering.
func (s *SpanReader) buildMembership(predicate *expression.Call) (esquery.Query, error) {
	ref, list, err := refAndListArgs(predicate)
	if err != nil {
		return nil, err
	}
	if len(list.Values) == 0 {
		return nil, fmt.Errorf("%w: %q compares against an empty list",
			tracestore.ErrFilterInvalid, predicate.Op)
	}
	// The presence test is built even for `in`, which does not need it, so that a reference
	// this reader cannot read is refused before the members are lowered one by one.
	present, err := s.buildExists(ref)
	if err != nil {
		return nil, err
	}
	// ReadFilterElement needs the field's type to read an element the list left untyped. An
	// attribute has no type to pass, and the element then comes back untyped, which is the form
	// this schema searches.
	var fieldType expression.FieldType
	if !ref.attribute {
		if field, found := expression.LookupField(ref.level, ref.name); found {
			fieldType = field.Type
		}
	}
	members := make([]esquery.Query, 0, len(list.Values))
	for _, value := range list.Values {
		element, err := tracestore.ReadFilterElement(list, fieldType, value)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", tracestore.ErrFilterInvalid, err)
		}
		member, err := s.buildComparison(expression.OpEq, ref, element)
		if err != nil {
			return nil, err
		}
		members = append(members, member)
	}
	if predicate.Op == expression.OpIn {
		return anyOf(members), nil
	}
	return holdsSomethingElse(present, anyOf(members)), nil
}

// holdsSomethingElse builds the negated leaf comparisons, `ne` and `not_in`. A comparison
// against a value the span does not carry is false, and only a boolean `not` flips that
// (RFC 0005 §5.3), so these ask for the spans that hold the reference and hold something
// else — not merely the ones a bare must_not would leave, which include every span missing
// the reference entirely.
func holdsSomethingElse(present, matching esquery.Query) esquery.Query {
	return esquery.NewBoolQuery().Must(present).MustNot(matching)
}

func (s *SpanReader) buildComparison(
	op expression.Operator,
	ref reference,
	value expression.Expression,
) (esquery.Query, error) {
	if ref.isField(expression.LevelSpan, expression.SpanFieldDuration) {
		return buildDurationComparison(op, value)
	}
	if ref.isField(expression.LevelSpan, expression.SpanFieldStartTime) {
		return buildStartTimeComparison(op, value)
	}
	text, err := constantText(value)
	if err != nil {
		return nil, err
	}
	if ref.attribute {
		if _, declared := value.(*expression.StringValue); declared && ordersValues(op) {
			return nil, errOrderedString(op, ref)
		}
		return s.buildAttributeComparison(op, ref, text)
	}
	switch {
	case ref.isField(expression.LevelSpan, expression.SpanFieldName):
		return buildOrderedTextComparison(operationNameField, op, ref, text)
	case ref.isField(expression.LevelResource, expression.ResourceFieldService):
		return buildTextComparison(serviceNameField, op, ref, text)
	case ref.isField(expression.LevelSpan, expression.SpanFieldTraceID):
		return buildTextComparison(traceIDField, op, ref, lowercaseHex(op, text))
	case ref.isField(expression.LevelSpan, expression.SpanFieldSpanID):
		return buildTextComparison(spanIDField, op, ref, lowercaseHex(op, text))
	case ref.isField(expression.LevelSpan, expression.SpanFieldKind):
		return s.buildSpanKindComparison(op, ref, text)
	case ref.isField(expression.LevelSpan, expression.SpanFieldStatus):
		return s.buildSpanStatusComparison(op, ref, text)
	case ref.isField(expression.LevelSpan, expression.SpanFieldStatusMessage):
		return s.buildSpanStatusMessageComparison(op, ref, text)
	case ref.isField(expression.LevelSpan, expression.SpanFieldTraceState):
		return s.buildNonEmptyTextAttributeComparison(expression.LevelSpan, op, ref, traceStateTag, text)
	case ref.isField(expression.LevelEvent, expression.EventFieldName):
		return s.buildTextAttributeComparison(eventNameAsAttribute.level, op, ref, eventNameKey, text)
	default:
		return nil, errUnsupportedField(ref)
	}
}

// lowercaseHex makes a constant match an identifier, which is a keyword holding the lowercase hex
// that pcommon.TraceID.String() and pcommon.SpanID.String() write, so that an uppercase constant
// matches rather than naming a term that finds nothing. A value is lowered. A pattern folds case
// instead, because lowering its text would turn an escape such as `\D` into another one; a pattern
// that switches the fold off again with (?-i) matches only lowercase hex, which is what is stored.
// Hex carries no order worth exposing.
func lowercaseHex(op expression.Operator, text string) string {
	if op == expression.OpRegex {
		return "(?i)" + text
	}
	return strings.ToLower(text)
}

// constantText returns the text that a constant contributes to a comparison. It accepts an untyped
// constant and one declaring string, because this schema compares text whether the reference is an
// attribute or a built-in field holding text, so a string declaration asks for the comparison the
// caller already gets. Any other declared type names typed storage this schema lacks
// (RFC 0005 §5.4).
func constantText(value expression.Expression) (string, error) {
	switch constant := value.(type) {
	case *expression.AnyValue:
		if constant != nil {
			return constant.Value, nil
		}
	case *expression.StringValue:
		if constant != nil {
			return constant.Value, nil
		}
	default:
	}
	return "", errTypedConstant(value)
}

// lengthOfTime reads the duration a constant carries. A finalized filter compares the duration field
// against a duration node; an untyped constant arrives from a tree that reached this reader without
// being finalized, and is read the way finalizing would have read it.
func lengthOfTime(value expression.Expression) (time.Duration, error) {
	switch constant := value.(type) {
	case *expression.DurationValue:
		if constant != nil {
			return constant.Value, nil
		}
	case *expression.AnyValue:
		if constant == nil {
			break
		}
		// An untyped constant reaches here from a tree that was not finalized, so it is read the way
		// finalizing would have read it rather than by a second parser of this package's own.
		read, err := tracestore.ReadFilterConstant(expression.FieldTypeDuration, constant.Value)
		if err != nil {
			return 0, fmt.Errorf(`%w: %q is not a duration such as "2s": %w`,
				tracestore.ErrFilterInvalid, constant.Value, err)
		}
		if duration, ok := read.(*expression.DurationValue); ok {
			return duration.Value, nil
		}
	default:
	}
	return 0, errTypedConstant(value)
}

// pointInTime reads the instant a constant carries, the way lengthOfTime reads a duration: a
// finalized filter carries a timestamp node, and an untyped constant is read as finalizing would.
func pointInTime(value expression.Expression) (time.Time, error) {
	switch constant := value.(type) {
	case *expression.TimestampValue:
		if constant != nil {
			return constant.Value, nil
		}
	case *expression.AnyValue:
		if constant == nil {
			break
		}
		read, err := tracestore.ReadFilterConstant(expression.FieldTypeTimestamp, constant.Value)
		if err != nil {
			return time.Time{}, fmt.Errorf(`%w: %q is not a timestamp such as "2026-01-02T03:04:05Z": %w`,
				tracestore.ErrFilterInvalid, constant.Value, err)
		}
		if instant, ok := read.(*expression.TimestampValue); ok {
			return instant.Value, nil
		}
	default:
	}
	return time.Time{}, errTypedConstant(value)
}

func (s *SpanReader) buildExists(ref reference) (esquery.Query, error) {
	switch {
	case ref.attribute:
		return s.buildAttributeExists(ref)
	case ref.isField(expression.LevelSpan, expression.SpanFieldName):
		return esquery.NewExistsQuery(operationNameField), nil
	case ref.isField(expression.LevelResource, expression.ResourceFieldService):
		return esquery.NewExistsQuery(serviceNameField), nil
	case ref.isField(expression.LevelSpan, expression.SpanFieldDuration):
		return esquery.NewExistsQuery(durationField), nil
	case ref.isField(expression.LevelSpan, expression.SpanFieldStartTime):
		return esquery.NewExistsQuery(startTimeField), nil
	case ref.isField(expression.LevelSpan, expression.SpanFieldTraceID):
		return esquery.NewExistsQuery(traceIDField), nil
	case ref.isField(expression.LevelSpan, expression.SpanFieldSpanID):
		return esquery.NewExistsQuery(spanIDField), nil
	case ref.isField(expression.LevelSpan, expression.SpanFieldKind),
		ref.isField(expression.LevelSpan, expression.SpanFieldStatus):
		return esquery.NewExistsQuery(spanIDField), nil
	case ref.isField(expression.LevelSpan, expression.SpanFieldStatusMessage):
		return s.buildSpanStatusMessageExists()
	case ref.isField(expression.LevelSpan, expression.SpanFieldTraceState):
		return s.buildNonEmptyAttributeExists(traceStateAsAttribute)
	case ref.isField(expression.LevelEvent, expression.EventFieldName):
		return s.buildAttributeExists(eventNameAsAttribute)
	default:
		return nil, errUnsupportedField(ref)
	}
}

func (s *SpanReader) buildAttributeComparison(
	op expression.Operator,
	ref reference,
	value string,
) (esquery.Query, error) {
	locations, ok := attributeLocations[ref.level]
	if !ok {
		return nil, errUnsupportedLevel(ref.level)
	}
	if isError, ok := asErrorTagEquality(op, ref, value); ok {
		// The write path records the error tag only for a span whose status is an error
		// (getTagFromStatusCode), so a span that succeeded carries no error tag and matching
		// error=false literally returns nothing. Read it as the complement — every span that
		// is not an error — as the legacy tag search and the in-memory store both do (#9096).
		errored := s.attributeQuery(locations, ref.name, termMatch("true"))
		if isError {
			return errored, nil
		}
		return esquery.NewBoolQuery().MustNot(errored), nil
	}
	match, err := s.attributeValueMatch(op, ref, value)
	if err != nil {
		return nil, err
	}
	return s.attributeQuery(locations, ref.name, match), nil
}

// buildTextAttributeComparison compares a built-in field stored as a text attribute at the
// given level (such as event.name).
func (s *SpanReader) buildTextAttributeComparison(
	level expression.Level,
	op expression.Operator,
	ref reference,
	key string,
	value string,
) (esquery.Query, error) {
	match, err := textValueMatch(op, ref, value)
	if err != nil {
		return nil, err
	}
	return s.attributeQuery(attributeLocations[level], key, match), nil
}

// buildNonEmptyTextAttributeComparison compares a built-in field stored as a text attribute
// (such as span.statusMessage or span.traceState) that treats "" as absent, requiring each
// matching attribute location to hold a non-empty value.
func (s *SpanReader) buildNonEmptyTextAttributeComparison(
	level expression.Level,
	op expression.Operator,
	ref reference,
	key string,
	value string,
) (esquery.Query, error) {
	match, err := textValueMatch(op, ref, value)
	if err != nil {
		return nil, err
	}
	return s.nonEmptyAttributeQuery(attributeLocations[level], key, match), nil
}

// buildSpanStatusMessageComparison lowers span.statusMessage to otel.status_description
// only when the span also carries status presence (error=true or otel.status_code), matching
// from_dbmodel.go where status_description on an unset span stays a plain attribute.
func (s *SpanReader) buildSpanStatusMessageComparison(
	op expression.Operator,
	ref reference,
	value string,
) (esquery.Query, error) {
	descQuery, err := s.buildNonEmptyTextAttributeComparison(expression.LevelSpan, op, ref, conventions.OtelStatusDescription, value)
	if err != nil {
		return nil, err
	}
	statusPresent, err := s.buildSpanStatusPresent()
	if err != nil {
		return nil, err
	}
	return allOf([]esquery.Query{descQuery, statusPresent}), nil
}

func (s *SpanReader) buildSpanStatusMessageExists() (esquery.Query, error) {
	descExists, err := s.buildNonEmptyAttributeExists(statusMessageAsAttribute)
	if err != nil {
		return nil, err
	}
	statusPresent, err := s.buildSpanStatusPresent()
	if err != nil {
		return nil, err
	}
	return allOf([]esquery.Query{descExists, statusPresent}), nil
}

// buildNonEmptyAttributeExists requires at least one attribute location to be present with a
// non-empty value, matching built-in fields such as traceState and statusMessage that treat ""
// as absent without letting an empty tag in one location hide a non-empty value in another.
func (s *SpanReader) buildNonEmptyAttributeExists(ref reference) (esquery.Query, error) {
	locations, ok := attributeLocations[ref.level]
	if !ok {
		return nil, errUnsupportedLevel(ref.level)
	}
	queries := make([]esquery.Query, 0, len(locations.object)+len(locations.nested))
	for _, field := range locations.object {
		attrField := s.objectAttributeField(field, ref.name)
		queries = append(queries, esquery.NewBoolQuery().
			Must(esquery.NewExistsQuery(attrField)).
			MustNot(esquery.NewTermQuery(attrField, "")))
	}
	for _, path := range locations.nested {
		queries = append(queries, esquery.NewNestedQuery(path, esquery.NewBoolQuery().
			Must(
				esquery.NewTermQuery(nestedField(path, tagKeyField), ref.name),
				esquery.NewTermQuery(nestedField(path, tagTypeField), string(dbmodel.StringType)),
			).
			MustNot(esquery.NewTermQuery(nestedField(path, tagValueField), ""))))
	}
	return anyOf(queries), nil
}

func (s *SpanReader) buildSpanStatusPresent() (esquery.Query, error) {
	codeExists, err := s.buildAttributeExists(statusCodeAsAttribute)
	if err != nil {
		return nil, err
	}
	errorTagQuery := s.attributeQuery(attributeLocations[expression.LevelSpan], errorTag, termMatch("true"))
	return anyOf([]esquery.Query{errorTagQuery, codeExists}), nil
}

// concreteSpanKinds lists the five non-unspecified span.kind tag values
// recognized by from_dbmodel.go; any missing or unrecognized value decodes as unspecified.
var concreteSpanKinds = []string{
	string(model.SpanKindClient),
	string(model.SpanKindServer),
	string(model.SpanKindProducer),
	string(model.SpanKindConsumer),
	string(model.SpanKindInternal),
}

// buildSpanKindComparison lowers span.kind against the span.kind tag written by
// getTagFromSpanKind and read by from_dbmodel.go. Any span lacking a recognized
// concrete kind (missing tag, "unspecified", or unrecognized value) decodes as "unspecified".
func (s *SpanReader) buildSpanKindComparison(
	op expression.Operator,
	ref reference,
	value string,
) (esquery.Query, error) {
	spanLoc := attributeLocations[expression.LevelSpan]
	switch op {
	case expression.OpEq:
		if value == "unspecified" {
			return s.unspecifiedSpanKindQuery(spanLoc), nil
		}
		return s.attributeQuery(spanLoc, model.SpanKindKey, termMatch(value)), nil
	case expression.OpRegex:
		match, err := forThisEngine(value)
		if err != nil {
			return nil, err
		}
		stored := s.attributeQuery(spanLoc, model.SpanKindKey, match)
		re, err := regexp.Compile(value)
		if err == nil && re.MatchString("unspecified") {
			return anyOf([]esquery.Query{stored, s.unspecifiedSpanKindQuery(spanLoc)}), nil
		}
		return stored, nil
	default:
		return nil, errUnorderedValue(op, ref)
	}
}

func (s *SpanReader) unspecifiedSpanKindQuery(spanLoc attributeLocation) esquery.Query {
	concrete := make([]esquery.Query, 0, len(concreteSpanKinds))
	for _, kind := range concreteSpanKinds {
		concrete = append(concrete, s.attributeQuery(spanLoc, model.SpanKindKey, termMatch(kind)))
	}
	return esquery.NewBoolQuery().MustNot(concrete...)
}

// buildSpanStatusComparison lowers span.status against the error=true and otel.status_code tags
// written by to_dbmodel.go and read by from_dbmodel.go: error=true takes precedence over
// otel.status_code, and otel.status_code is matched case-insensitively. An "unset" status
// matches neither representation.
func (s *SpanReader) buildSpanStatusComparison(
	op expression.Operator,
	ref reference,
	value string,
) (esquery.Query, error) {
	if op != expression.OpEq {
		if ordersValues(op) {
			return nil, errUnorderedValue(op, ref)
		}
		return nil, fmt.Errorf("%w: it does not support the operator %q on %q",
			tracestore.ErrFilterUnsupported, op, ref.name)
	}
	spanLoc := attributeLocations[expression.LevelSpan]
	errorTagQuery := s.attributeQuery(spanLoc, errorTag, termMatch("true"))
	errorCodeQuery := anyOf([]esquery.Query{
		s.attributeQuery(spanLoc, conventions.OtelStatusCode, termMatch("ERROR")),
		s.attributeQuery(spanLoc, conventions.OtelStatusCode, termMatch("error")),
	})
	okCodeQuery := anyOf([]esquery.Query{
		s.attributeQuery(spanLoc, conventions.OtelStatusCode, termMatch("OK")),
		s.attributeQuery(spanLoc, conventions.OtelStatusCode, termMatch("ok")),
	})

	switch value {
	case "ok":
		return esquery.NewBoolQuery().Must(okCodeQuery).MustNot(errorTagQuery), nil
	case "error":
		return anyOf([]esquery.Query{errorTagQuery, errorCodeQuery}), nil
	case "unset":
		return esquery.NewBoolQuery().MustNot(okCodeQuery, errorTagQuery, errorCodeQuery), nil
	default:
		return nil, fmt.Errorf("%w: %q is not a span.status word", tracestore.ErrFilterInvalid, value)
	}
}

// nonEmptyAttributeQuery matches an attribute in any of its locations where the value
// satisfies match and is not empty-string, so an empty attribute in one location does
// not match or mask a non-empty value in another.
func (s *SpanReader) nonEmptyAttributeQuery(locations attributeLocation, key string, match valueMatch) esquery.Query {
	queries := make([]esquery.Query, 0, len(locations.object)+len(locations.nested))
	for _, field := range locations.object {
		attrField := s.objectAttributeField(field, key)
		queries = append(queries, esquery.NewBoolQuery().
			Must(match(attrField)).
			MustNot(esquery.NewTermQuery(attrField, "")))
	}
	for _, path := range locations.nested {
		queries = append(queries, esquery.NewNestedQuery(path, esquery.NewBoolQuery().
			Must(
				esquery.NewTermQuery(nestedField(path, tagKeyField), key),
				esquery.NewTermQuery(nestedField(path, tagTypeField), string(dbmodel.StringType)),
				match(nestedField(path, tagValueField)),
			).
			MustNot(esquery.NewTermQuery(nestedField(path, tagValueField), ""))))
	}
	return anyOf(queries)
}

// attributeQuery matches an attribute in every field its level keeps attributes in.
func (s *SpanReader) attributeQuery(locations attributeLocation, key string, match valueMatch) esquery.Query {
	queries := make([]esquery.Query, 0, len(locations.object)+len(locations.nested))
	for _, field := range locations.object {
		queries = append(queries, match(s.objectAttributeField(field, key)))
	}
	for _, path := range locations.nested {
		queries = append(queries, esquery.NewNestedQuery(path, esquery.NewBoolQuery().Must(
			esquery.NewTermQuery(nestedField(path, tagKeyField), key),
			match(nestedField(path, tagValueField)),
		)))
	}
	return anyOf(queries)
}

func (s *SpanReader) buildAttributeExists(ref reference) (esquery.Query, error) {
	locations, ok := attributeLocations[ref.level]
	if !ok {
		return nil, errUnsupportedLevel(ref.level)
	}
	queries := make([]esquery.Query, 0, len(locations.object)+len(locations.nested))
	for _, field := range locations.object {
		queries = append(queries, esquery.NewExistsQuery(s.objectAttributeField(field, ref.name)))
	}
	for _, path := range locations.nested {
		queries = append(queries, esquery.NewNestedQuery(path,
			esquery.NewTermQuery(nestedField(path, tagKeyField), ref.name)))
	}
	return anyOf(queries), nil
}

// objectAttributeField is where the flattened representation keeps one attribute. Its leaf
// is the attribute key with dots replaced, because a dot in a field name would read as a
// step into a subobject.
func (s *SpanReader) objectAttributeField(field, key string) string {
	return field + "." + s.dotReplacer.ReplaceDot(key)
}

func nestedField(path, field string) string {
	return path + "." + field
}

// attributeValueMatch chooses how a comparison tests an attribute value. Every value is indexed
// as a keyword, which is what serves equality and patterns. Ordering needs the numeric sub-field
// the typed-attribute mapping adds beside that keyword, so it is served only where that mapping
// is configured.
func (s *SpanReader) attributeValueMatch(op expression.Operator, ref reference, value string) (valueMatch, error) {
	switch op {
	case expression.OpEq:
		return termMatch(value), nil
	case expression.OpRegex:
		return forThisEngine(value)
	case expression.OpGt, expression.OpLt, expression.OpGte, expression.OpLte:
		return s.orderedAttributeMatch(op, ref, value)
	default:
		return nil, errUnorderedValue(op, ref)
	}
}

// orderedAttributeMatch orders an attribute against a numeric bound, over the sub-field the
// typed-attribute mapping indexes the value in (RFC 0015). Without that mapping there is nothing
// numeric to range over, and a range over the keyword would compare lexicographically, where "9"
// is greater than "10" — so the predicate is refused instead. indices.spans.numeric_attributes is
// what says the mapping is configured. It reaches only indices created after it was turned on,
// and a range over an older index matches nothing rather than failing, so the predicate finds
// nothing in those indices until retention has turned them over (RFC 0005 §7).
//
// The sub-field is mapped with coerce: false, so it holds only values that arrived as numbers. An
// attribute a service wrote as text is therefore absent from it, and a numeric predicate on that
// attribute matches nothing rather than matching the text lexicographically.
func (s *SpanReader) orderedAttributeMatch(op expression.Operator, ref reference, value string) (valueMatch, error) {
	if !s.numericAttributes {
		return nil, errNumericAttributesOff(op, ref)
	}
	// ParseFloat accepts NaN and the infinities, which no range can be built over and which
	// the request body cannot even encode, so they are refused with the other non-numbers.
	bound, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(bound) || math.IsInf(bound, 0) {
		return nil, errNotANumber(op, ref, value)
	}
	return func(field string) esquery.Query {
		return numberComparisons[op](nestedField(field, numberSubField), bound)
	}, nil
}

// numberComparisons is how each ordering operator tests the numeric sub-field of an attribute.
var numberComparisons = map[expression.Operator]func(field string, bound float64) esquery.Query{
	expression.OpGt: func(field string, bound float64) esquery.Query {
		return esquery.NewRangeQuery(field).Gt(bound)
	},
	expression.OpGte: func(field string, bound float64) esquery.Query {
		return esquery.NewRangeQuery(field).Gte(bound)
	},
	expression.OpLt: func(field string, bound float64) esquery.Query {
		return esquery.NewRangeQuery(field).Lt(bound)
	},
	expression.OpLte: func(field string, bound float64) esquery.Query {
		return esquery.NewRangeQuery(field).Lte(bound)
	},
}

func termMatch(value string) valueMatch {
	return func(field string) esquery.Query { return esquery.NewTermQuery(field, value) }
}

// buildTextComparison compares a built-in field held as a keyword — a service name — which
// supports equality and patterns but carries no order worth exposing.
func buildTextComparison(
	field string,
	op expression.Operator,
	ref reference,
	value string,
) (esquery.Query, error) {
	switch op {
	case expression.OpEq:
		return esquery.NewTermQuery(field, value), nil
	case expression.OpRegex:
		match, err := forThisEngine(value)
		if err != nil {
			return nil, err
		}
		return match(field), nil
	default:
		return nil, errUnorderedValue(op, ref)
	}
}

// buildOrderedTextComparison compares a built-in text field held as a keyword. Keyword range
// queries compare lexicographically, which is the ordered comparison RFC 0005 defines for text.
func buildOrderedTextComparison(
	field string,
	op expression.Operator,
	ref reference,
	value string,
) (esquery.Query, error) {
	match, err := textValueMatch(op, ref, value)
	if err != nil {
		return nil, err
	}
	return match(field), nil
}

// textValueMatch chooses how to compare a built-in text field. Keyword range queries compare
// lexicographically, which is the ordered comparison RFC 0005 defines for text.
func textValueMatch(op expression.Operator, ref reference, value string) (valueMatch, error) {
	switch op {
	case expression.OpEq:
		return termMatch(value), nil
	case expression.OpRegex:
		return forThisEngine(value)
	case expression.OpGt:
		return func(field string) esquery.Query { return esquery.NewRangeQuery(field).Gt(value) }, nil
	case expression.OpGte:
		return func(field string) esquery.Query { return esquery.NewRangeQuery(field).Gte(value) }, nil
	case expression.OpLt:
		return func(field string) esquery.Query { return esquery.NewRangeQuery(field).Lt(value) }, nil
	case expression.OpLte:
		return func(field string) esquery.Query { return esquery.NewRangeQuery(field).Lte(value) }, nil
	default:
		return nil, errUnorderedValue(op, ref)
	}
}

// numericComparisons is how each operator tests a field this schema indexes as a number: the
// duration and the start time, both longs holding microseconds.
var numericComparisons = map[expression.Operator]func(field string, micros uint64) esquery.Query{
	expression.OpEq: func(field string, micros uint64) esquery.Query {
		return esquery.NewTermQuery(field, micros)
	},
	expression.OpGt: func(field string, micros uint64) esquery.Query {
		return esquery.NewRangeQuery(field).Gt(micros)
	},
	expression.OpGte: func(field string, micros uint64) esquery.Query {
		return esquery.NewRangeQuery(field).Gte(micros)
	},
	expression.OpLt: func(field string, micros uint64) esquery.Query {
		return esquery.NewRangeQuery(field).Lt(micros)
	},
	expression.OpLte: func(field string, micros uint64) esquery.Query {
		return esquery.NewRangeQuery(field).Lte(micros)
	},
}

// buildDurationComparison compares the span duration, which the field holds in microseconds. The
// operator is resolved before the value is read, so an operator the duration has no answer for is
// refused as that rather than as a value of the wrong kind.
func buildDurationComparison(op expression.Operator, value expression.Expression) (esquery.Query, error) {
	compare, ok := numericComparisons[op]
	if !ok {
		return nil, fmt.Errorf("%w: it does not support the operator %q on a duration",
			tracestore.ErrFilterUnsupported, op)
	}
	duration, err := lengthOfTime(value)
	if err != nil {
		return nil, err
	}
	return compare(durationField, model.DurationAsMicroseconds(duration)), nil
}

// buildStartTimeComparison compares the span start time, which the field holds as microseconds
// since the epoch, against a timestamp constant.
func buildStartTimeComparison(op expression.Operator, value expression.Expression) (esquery.Query, error) {
	compare, ok := numericComparisons[op]
	if !ok {
		return nil, fmt.Errorf("%w: it does not support the operator %q on a timestamp",
			tracestore.ErrFilterUnsupported, op)
	}
	instant, err := pointInTime(value)
	if err != nil {
		return nil, err
	}
	return compare(startTimeField, model.TimeAsEpochMicroseconds(instant)), nil
}

// asErrorTagEquality reports through ok whether a predicate tests the error tag for a
// boolean, the one attribute whose absence carries meaning, and through isError which side of
// it was asked for. The tag is written on the span, so a resource-level reference is not it.
func asErrorTagEquality(
	op expression.Operator,
	ref reference,
	value string,
) (isError bool, ok bool) {
	if op != expression.OpEq || ref.name != errorTag {
		return false, false
	}
	if ref.level != "" && ref.level != expression.LevelSpan {
		return false, false
	}
	isError, err := strconv.ParseBool(value)
	if err != nil {
		return false, false
	}
	return isError, true
}

// allOf and anyOf combine clauses, returning the one clause there is rather than wrapping a
// single alternative in a bool query that would mean the same thing.
func allOf(queries []esquery.Query) esquery.Query {
	if len(queries) == 1 {
		return queries[0]
	}
	return esquery.NewBoolQuery().Must(queries...)
}

func anyOf(queries []esquery.Query) esquery.Query {
	if len(queries) == 1 {
		return queries[0]
	}
	return esquery.NewBoolQuery().Should(queries...)
}

func refArg(predicate *expression.Call) (reference, error) {
	if len(predicate.Args) != 1 {
		return reference{}, errArity(predicate)
	}
	ref, ok := asReference(predicate.Args[0])
	if !ok {
		return reference{}, fmt.Errorf("%w: %q reads a value on the span",
			tracestore.ErrFilterInvalid, predicate.Op)
	}
	return ref, nil
}

// refAndConstantArgs reads the operands of a comparison. A finalized filter puts the reference
// first (RFC 0005 §5.3), so the second operand is the constant; two references is a valid filter
// this engine has no expression for, and is refused as unsupported rather than misread.
func refAndConstantArgs(predicate *expression.Call) (reference, expression.Expression, error) {
	if len(predicate.Args) != 2 {
		return reference{}, nil, errArity(predicate)
	}
	ref, refOK := asReference(predicate.Args[0])
	if !refOK || isReference(predicate.Args[1]) {
		return reference{}, nil, errRefAgainstConstant(predicate)
	}
	return ref, predicate.Args[1], nil
}

func refAndListArgs(predicate *expression.Call) (reference, *expression.List, error) {
	if len(predicate.Args) != 2 {
		return reference{}, nil, errArity(predicate)
	}
	ref, refOK := asReference(predicate.Args[0])
	list, listOK := predicate.Args[1].(*expression.List)
	if !refOK || !listOK || list == nil {
		return reference{}, nil, errRefAgainstConstant(predicate)
	}
	return ref, list, nil
}

func isReference(term expression.Expression) bool {
	_, ok := asReference(term)
	return ok
}

func errArity(predicate *expression.Call) error {
	return fmt.Errorf("%w: %q cannot take %d arguments",
		tracestore.ErrFilterInvalid, predicate.Op, len(predicate.Args))
}

// errRefAgainstConstant refuses an operand shape the query engine has no expression for.
// Comparing two values read off the same span needs a script, which is too costly to run
// over every candidate span to offer here.
func errRefAgainstConstant(predicate *expression.Call) error {
	return fmt.Errorf("%w: it evaluates %q against a constant only",
		tracestore.ErrFilterUnsupported, predicate.Op)
}

func errUnsupportedLevel(level expression.Level) error {
	return fmt.Errorf("%w: it does not index the %q level", tracestore.ErrFilterUnsupported, level)
}

func errUnsupportedField(ref reference) error {
	return fmt.Errorf("%w: it does not support the built-in field %q of the %q level",
		tracestore.ErrFilterUnsupported, ref.name, ref.level)
}

// ordersValues reports whether op compares its operands by order rather than by identity.
func ordersValues(op expression.Operator) bool {
	switch op {
	case expression.OpGt, expression.OpLt, expression.OpGte, expression.OpLte:
		return true
	default:
		return false
	}
}

// errOrderedString refuses an ordering predicate whose bound declares the string type. The
// declaration asks for the string-typed values ordered as strings (RFC 0005 §5.4), and this
// schema orders an attribute only as a number: lowering the bound onto the numeric sub-field
// would match numbers and skip the strings, the opposite of what was asked.
func errOrderedString(op expression.Operator, ref reference) error {
	return fmt.Errorf("%w: it orders %q only as a number, so it cannot evaluate %q against a string constant",
		tracestore.ErrFilterUnsupported, ref.name, op)
}

func errUnorderedValue(op expression.Operator, ref reference) error {
	return fmt.Errorf("%w: it indexes %q as a keyword rather than a number, so it cannot evaluate %q on it",
		tracestore.ErrFilterUnsupported, ref.name, op)
}

// errNumericAttributesOff refuses an ordering predicate on an attribute while the numeric
// sub-field is not configured. It names the setting, because unlike a built-in keyword field an
// attribute can be ordered once the operator turns it on.
func errNumericAttributesOff(op expression.Operator, ref reference) error {
	return fmt.Errorf("%w: it indexes %q as a keyword rather than a number, so it cannot evaluate %q on it; set indices.spans.numeric_attributes to index attribute values as numbers as well",
		tracestore.ErrFilterUnsupported, ref.name, op)
}

// errNotANumber refuses an ordering predicate whose bound is not a number. The operator asks for a
// numeric reading of the attribute (RFC 0005 §5.3), so a bound that is not a number describes no
// comparison this schema could make, whatever the stored values are.
func errNotANumber(op expression.Operator, ref reference, value string) error {
	return fmt.Errorf("%w: %q on %q compares against a number, and %q is not one",
		tracestore.ErrFilterInvalid, op, ref.name, value)
}

// errTypedConstant refuses a constant that declares a type this schema cannot search. A declared
// type is authoritative: the backend must match only the values stored at that type (RFC 0005 §5.4).
// This schema stores every attribute value as text, so it can honor a string declaration but has
// nowhere to search for an integer, a double or a boolean. RFC 0015 adds the typed indexing that
// would make those searchable.
func errTypedConstant(value expression.Expression) error {
	return fmt.Errorf("%w: %s declares a type this schema cannot search",
		tracestore.ErrFilterUnsupported, constantKind(value))
}

// constantKind names a constant in an error, by the wire type it declares rather than by its Go
// type, since the wire type is what a caller wrote.
func constantKind(value expression.Expression) string {
	switch value.(type) {
	case *expression.StringValue:
		return "a string constant"
	case *expression.IntValue:
		return "an integer constant"
	case *expression.DoubleValue:
		return "a floating-point constant"
	case *expression.BoolValue:
		return "a boolean constant"
	case *expression.DurationValue:
		return "a duration constant"
	case *expression.TimestampValue:
		return "a timestamp constant"
	default:
		return "that operand"
	}
}
