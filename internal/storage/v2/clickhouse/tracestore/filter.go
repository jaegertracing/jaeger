// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.opentelemetry.io/collector/pdata/pcommon"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// filterLowerings maps each operator that this reader evaluates to the function that lowers a
// predicate of that operator. It is filled in init and not in its declaration, because the
// lowerings of and, or and not call buildFilterCondition, which reads the map.
var filterLowerings map[expression.Operator]filterLowering

// filterLowering lowers predicate into a condition, appended to q at indent, and returns args
// extended with the values that the condition binds.
type filterLowering func(q *sqlBuilder, indent int, args []any, metadata attributeMetadata, predicate *expression.Call) ([]any, error)

func init() {
	filterLowerings = map[expression.Operator]filterLowering{
		expression.OpAnd:    (*sqlBuilder).buildBooleanCondition,
		expression.OpOr:     (*sqlBuilder).buildBooleanCondition,
		expression.OpNot:    (*sqlBuilder).buildNotCondition,
		expression.OpEq:     (*sqlBuilder).buildComparisonCondition,
		expression.OpNe:     (*sqlBuilder).buildComparisonCondition,
		expression.OpGt:     (*sqlBuilder).buildComparisonCondition,
		expression.OpLt:     (*sqlBuilder).buildComparisonCondition,
		expression.OpGte:    (*sqlBuilder).buildComparisonCondition,
		expression.OpLte:    (*sqlBuilder).buildComparisonCondition,
		expression.OpExists: (*sqlBuilder).buildExistsCondition,
		expression.OpIn:     (*sqlBuilder).buildMembershipCondition,
		expression.OpNotIn:  (*sqlBuilder).buildMembershipCondition,
	}
}

// FilterCapabilities declares the part of the RFC 0005 filter model this reader evaluates
// natively: every level of attributes, and the operators that filterLowerings has a lowering
// for. The declaration is coarser than the lowering, as the elasticsearch backend's is: the
// lowering refuses an operator on a reference for which it cannot evaluate that operator,
// such as an ordered comparison on an attribute, rather than approximating it.
func FilterCapabilities() tracestore.FilterCapabilities {
	return tracestore.FilterCapabilities{
		Levels: []expression.Level{
			expression.LevelSpan,
			expression.LevelResource,
			expression.LevelScope,
			expression.LevelEvent,
			expression.LevelLink,
		},
		Operators: slices.Sorted(maps.Keys(filterLowerings)),
	}
}

// sqlComparisonOperators maps each comparison operator this lowering evaluates to its SQL
// spelling. Only span.duration takes the four ordered ones. The ne operator has no entry,
// because its condition negates an equality.
var sqlComparisonOperators = map[expression.Operator]string{
	expression.OpEq:  "=",
	expression.OpGt:  ">",
	expression.OpLt:  "<",
	expression.OpGte: ">=",
	expression.OpLte: "<=",
}

// builtinFieldColumn is one built-in field's SQL column and the type its constant is read as.
type builtinFieldColumn struct {
	column    string
	fieldType expression.FieldType
	// emptyMeansAbsent is set for a field that a span can lack, which the column stores as an
	// empty string. The exists, ne, in and not_in operators do not match such a span
	// (RFC 0005 §5.3).
	emptyMeansAbsent bool
}

// presenceSQL returns the condition that the span has the field.
func (c builtinFieldColumn) presenceSQL() string {
	if c.emptyMeansAbsent {
		return c.column + " != ''"
	}
	return "true"
}

// appendCondition writes on its own line the condition that the span has the field and that
// the field passes comparisonSQL, the SQL that follows the column, such as " IN (?)".
func (c builtinFieldColumn) appendCondition(q *sqlBuilder, indent int, comparisonSQL string) {
	conditionSQL := c.column + comparisonSQL
	if c.emptyMeansAbsent {
		conditionSQL = "(" + c.presenceSQL() + " AND " + conditionSQL + ")"
	}
	q.appendNewlineAndIndent(indent)
	q.WriteString(conditionSQL)
}

// appendNegatedCondition writes on its own line the condition of the ne and not_in operators:
// the span has the field and the field does not pass comparisonSQL, which is the comparison
// of the operator that is negated.
func (c builtinFieldColumn) appendNegatedCondition(q *sqlBuilder, indent int, comparisonSQL string) {
	noMatchSQL := "NOT (" + c.column + comparisonSQL + ")"
	if c.emptyMeansAbsent {
		noMatchSQL = "(" + c.presenceSQL() + " AND " + noMatchSQL + ")"
	}
	q.appendNewlineAndIndent(indent)
	q.WriteString(noMatchSQL)
}

// builtinFieldColumns is the built-in fields this lowering compares, keyed by level and name.
// The spans table stores most of the others (trace_state, parent_span_id, status_message,
// scope_name, scope_version, events.name, links.trace_id and so on), but this first increment
// maps only these five; a field not listed here is refused (errUnsupportedField) rather than
// approximated. resource.schemaURL and scope.schemaURL have no column at all.
var builtinFieldColumns = map[expression.Level]map[string]builtinFieldColumn{
	expression.LevelSpan: {
		expression.SpanFieldName: {
			column:    "s.name",
			fieldType: expression.FieldTypeString,
		},
		expression.SpanFieldKind: {
			column:    "s.kind",
			fieldType: expression.FieldTypeSpanKind,
		},
		expression.SpanFieldStatus: {
			column:    "s.status_code",
			fieldType: expression.FieldTypeSpanStatus,
		},
		expression.SpanFieldDuration: {
			column:    "s.duration",
			fieldType: expression.FieldTypeDuration,
		},
	},
	expression.LevelResource: {
		expression.ResourceFieldService: {
			column:           "s.service_name",
			fieldType:        expression.FieldTypeString,
			emptyMeansAbsent: true,
		},
	},
}

// lookupFilterAttributeMetadata looks up in attribute_metadata, in a single query, every
// attribute key of predicate whose lowering depends on the types that the key is stored with,
// so that one filter looks a key up once. A key with no metadata comes back absent, and the
// untypedAttributeCandidates function says what an equality then compares. The metadata is
// cached, so for the lifetime of a cache entry the lowering does not see a type or a level
// that a key gained after the entry was loaded.
func (r *Reader) lookupFilterAttributeMetadata(ctx context.Context, predicate *expression.Call) (attributeMetadata, error) {
	keys := pcommon.NewMap()
	collectMetadataKeys(predicate, keys)
	if keys.Len() == 0 {
		return attributeMetadata{}, nil
	}
	metadata, err := r.getAttributeMetadata(ctx, keys)
	if err != nil {
		return nil, fmt.Errorf("failed to get attribute metadata: %w", err)
	}
	return metadata, nil
}

// buildFilterCondition lowers predicate into the SQL WHERE tree, appended to q at indent, and
// returns the updated bind arguments. metadata is the attribute metadata already looked
// up for the whole tree by lookupFilterAttributeMetadata, so no part of the lowering queries
// attribute_metadata again. It mirrors the elasticsearch backend's buildFilterQuery: the filter
// arrives already checked against FilterCapabilities when it comes through the query service,
// but a remote-storage client can reach this reader without that check, so every refusal is
// made here too rather than assumed.
func (q *sqlBuilder) buildFilterCondition(
	indent int,
	args []any,
	metadata attributeMetadata,
	predicate *expression.Call,
) ([]any, error) {
	lower, ok := filterLowerings[predicate.Op]
	if !ok {
		return nil, fmt.Errorf("%w: it does not support the operator %q", tracestore.ErrFilterUnsupported, predicate.Op)
	}
	return lower(q, indent, args, metadata, predicate)
}

// buildNotCondition lowers not, which wraps the condition of its one argument in NOT.
func (q *sqlBuilder) buildNotCondition(indent int, args []any, metadata attributeMetadata, predicate *expression.Call) ([]any, error) {
	if len(predicate.Args) != 1 {
		return nil, errArity(predicate)
	}
	// A nil *expression.Call still asserts ok, since only the pointer is nil, so it is
	// checked separately or the recursion dereferences it instead of refusing.
	child, ok := predicate.Args[0].(*expression.Call)
	if !ok || child == nil {
		return nil, fmt.Errorf("%w: %q negates a predicate, not a value", tracestore.ErrFilterInvalid, predicate.Op)
	}
	q.appendNewlineAndIndent(indent)
	q.WriteString("NOT (")
	args, err := q.buildFilterCondition(indent+1, args, metadata, child)
	if err != nil {
		return nil, err
	}
	q.appendNewlineAndIndent(indent)
	q.WriteString(")")
	return args, nil
}

// buildBooleanCondition lowers and/or: each argument is itself a predicate, joined by the
// operator's SQL keyword and wrapped in parentheses so precedence survives nesting.
func (q *sqlBuilder) buildBooleanCondition(
	indent int,
	args []any,
	metadata attributeMetadata,
	predicate *expression.Call,
) ([]any, error) {
	if len(predicate.Args) == 0 {
		return nil, errArity(predicate)
	}
	sep := "AND"
	if predicate.Op == expression.OpOr {
		sep = "OR"
	}
	q.appendNewlineAndIndent(indent)
	q.WriteString("(")
	for i, arg := range predicate.Args {
		child, ok := arg.(*expression.Call)
		if !ok || child == nil {
			return nil, fmt.Errorf("%w: %q combines predicates, not values", tracestore.ErrFilterInvalid, predicate.Op)
		}
		if i > 0 {
			q.appendNewlineAndIndent(indent + 1)
			q.WriteString(sep)
		}
		var err error
		args, err = q.buildFilterCondition(indent+1, args, metadata, child)
		if err != nil {
			return nil, err
		}
	}
	q.appendNewlineAndIndent(indent)
	q.WriteString(")")
	return args, nil
}

// buildComparisonCondition dispatches a comparison to the built-in-field or attribute path by
// the shape of its first operand; a finalized filter puts the reference first (RFC 0005 §5.3)
// and a constant second.
func (q *sqlBuilder) buildComparisonCondition(
	indent int,
	args []any,
	metadata attributeMetadata,
	predicate *expression.Call,
) ([]any, error) {
	if len(predicate.Args) != 2 {
		return nil, errArity(predicate)
	}
	switch predicate.Args[1].(type) {
	case *expression.FieldRef, *expression.AttributeRef, *expression.NestedRef, *expression.Call:
		return nil, fmt.Errorf("%w: %q compares a field or attribute against a constant, not another reference or predicate",
			tracestore.ErrFilterInvalid, predicate.Op)
	}
	switch ref := predicate.Args[0].(type) {
	case *expression.FieldRef:
		return q.buildFieldComparison(indent, args, predicate.Op, *ref, predicate.Args[1])
	case *expression.AttributeRef:
		if predicate.Op != expression.OpEq && predicate.Op != expression.OpNe {
			return nil, fmt.Errorf("%w: it does not order attributes, so it cannot evaluate %q on %q",
				tracestore.ErrFilterUnsupported, predicate.Op, ref.Key)
		}
		constants := []expression.Expression{predicate.Args[1]}
		return q.buildAttributeMembership(indent, args, metadata, *ref, constants, predicate.Op == expression.OpNe)
	default:
		return nil, fmt.Errorf("%w: %q compares a field or attribute against a constant",
			tracestore.ErrFilterInvalid, predicate.Op)
	}
}

// buildFieldComparison lowers a comparison of a built-in field onto its column. Equality and
// inequality reach every mapped field; the ordered comparisons reach span.duration only, since the other
// mapped fields hold words (span.kind, span.status, which RFC 0005 §5.4 says have no order) or
// names, whose lexicographic ordering this increment does not lower.
func (q *sqlBuilder) buildFieldComparison(
	indent int,
	args []any,
	op expression.Operator,
	ref expression.FieldRef,
	valueExpr expression.Expression,
) ([]any, error) {
	// Every level is indexed, so a built-in field with no entry is unsupported as a field,
	// whichever level it belongs to.
	mapping, ok := builtinFieldColumns[ref.Level][ref.Name]
	if !ok {
		return nil, errUnsupportedField(ref)
	}
	if op != expression.OpEq && op != expression.OpNe && mapping.fieldType != expression.FieldTypeDuration {
		return nil, fmt.Errorf("%w: it does not order the built-in field %q of the %q level, so it cannot evaluate %q on it",
			tracestore.ErrFilterUnsupported, ref.Name, ref.Level, op)
	}
	value, err := builtinFieldValue(mapping.fieldType, valueExpr)
	if err != nil {
		return nil, err
	}
	if op == expression.OpNe {
		mapping.appendNegatedCondition(q, indent, " = ?")
	} else {
		q.appendNewlineAndIndent(indent)
		q.WriteString(mapping.column + " " + sqlComparisonOperators[op] + " ?")
	}
	return append(args, value), nil
}

// builtinFieldValue reads valueExpr as the bind value a built-in field's column compares
// against. The query boundary already resolved an untyped constant against the field's type
// (RFC 0005 §5.4) before this reader ever sees it, so a mismatch here means a remote-storage
// client skipped that step, not that the caller wrote something unusual.
func builtinFieldValue(fieldType expression.FieldType, valueExpr expression.Expression) (any, error) {
	switch fieldType {
	case expression.FieldTypeString:
		v, ok := valueExpr.(*expression.StringValue)
		if !ok {
			return nil, errTypedConstant(valueExpr)
		}
		return v.Value, nil
	case expression.FieldTypeSpanKind:
		v, ok := valueExpr.(*expression.StringValue)
		if !ok {
			return nil, errTypedConstant(valueExpr)
		}
		return spanKindColumnValue(v.Value), nil
	case expression.FieldTypeSpanStatus:
		v, ok := valueExpr.(*expression.StringValue)
		if !ok {
			return nil, errTypedConstant(valueExpr)
		}
		return spanStatusColumnValue(v.Value)
	case expression.FieldTypeDuration:
		v, ok := valueExpr.(*expression.DurationValue)
		if !ok {
			return nil, errTypedConstant(valueExpr)
		}
		return v.Value.Nanoseconds(), nil
	default:
		return nil, fmt.Errorf("%w: it does not support the built-in field type %q",
			tracestore.ErrFilterUnsupported, fieldType)
	}
}

// spanKindColumnValue maps an RFC 0005 span.kind word to the value the kind column stores.
// SpanKindToString (dbmodel's own writer) already lowercases every kind but the unspecified
// one, which it stores as "" rather than the word "unspecified" (jptrace.SpanKindToString);
// every other word already matches the column verbatim.
func spanKindColumnValue(word string) string {
	if word == "unspecified" {
		return ""
	}
	return word
}

// spanStatusColumnValue maps an RFC 0005 span.status word to the value the status_code column
// stores: ptrace.StatusCode's own Stringer, capitalized, which is what the writer records
// (dbmodel.spanToRow's StatusCode field). span.status holds one of a closed set of words
// (RFC 0005 §5.4), and the query boundary already refuses anything outside it; a word this
// reader does not recognize means a remote-storage client skipped that check, so it is refused
// here too rather than silently read as "unset".
func spanStatusColumnValue(word string) (string, error) {
	switch word {
	case "ok":
		return "Ok", nil
	case "error":
		return "Error", nil
	case "unset":
		return "Unset", nil
	default:
		return "", fmt.Errorf("%w: %q is not a span.status word", tracestore.ErrFilterInvalid, word)
	}
}

// attributeEqCandidates returns the conditions that an equality of the attribute with
// valueExpr is lowered to, against metadata already looked up. An explicitly typed constant
// (StringValue, IntValue, DoubleValue, BoolValue) matches only that stored type, the same
// authoritative-type rule RFC 0005 §5.4 states; an untyped AnyValue resolves against whatever
// type(s) metadata reports the key stored at the requested level(s), and is compared as a
// string when the metadata reports no type that reads the constant.
func attributeEqCandidates(
	metadata attributeMetadata,
	key string,
	levels []expression.Level,
	valueExpr expression.Expression,
) ([]attributeCandidate, error) {
	switch v := valueExpr.(type) {
	case *expression.StringValue:
		return typedAttributeEqCandidates(key, levels, pcommon.ValueTypeStr, v.Value), nil
	case *expression.IntValue:
		return typedAttributeEqCandidates(key, levels, pcommon.ValueTypeInt, v.Value), nil
	case *expression.DoubleValue:
		return typedAttributeEqCandidates(key, levels, pcommon.ValueTypeDouble, v.Value), nil
	case *expression.BoolValue:
		return typedAttributeEqCandidates(key, levels, pcommon.ValueTypeBool, v.Value), nil
	case *expression.AnyValue:
		return untypedAttributeCandidates(metadata, key, levels, v.Value), nil
	default:
		return nil, errTypedConstant(valueExpr)
	}
}

// attributeLevelsToSearch returns the levels ref.Level names. An unqualified reference searches
// the span and resource levels (RFC 0005 §5.1), not all five: that wider fallback belongs to
// the legacy Attributes map's own contract, not this filter's.
func attributeLevelsToSearch(level expression.Level) ([]expression.Level, error) {
	switch level {
	case expression.LevelSpan, expression.LevelResource, expression.LevelScope, expression.LevelEvent, expression.LevelLink:
		return []expression.Level{level}, nil
	case "":
		return []expression.Level{expression.LevelSpan, expression.LevelResource}, nil
	default:
		return nil, errUnsupportedLevel(level)
	}
}

// attributeCandidate is one (level, typed value) pair an attribute equality is lowered to: one
// condition on that level's column of that type.
type attributeCandidate struct {
	level expression.Level
	tav   typedAttributeValue
}

// typedAttributeEqCandidates returns an equality of one declared type at every level in levels.
func typedAttributeEqCandidates(
	key string,
	levels []expression.Level,
	valueType pcommon.ValueType,
	value any,
) []attributeCandidate {
	candidates := make([]attributeCandidate, 0, len(levels))
	for _, level := range levels {
		candidates = append(candidates, attributeCandidate{
			level: level,
			tav: typedAttributeValue{
				key:       key,
				value:     value,
				valueType: valueType,
			},
		})
	}
	return candidates
}

// appendAttributeCandidates ORs one condition per candidate, wrapped in parentheses so the
// disjunction survives nesting.
func (q *sqlBuilder) appendAttributeCandidates(indent int, args []any, candidates []attributeCandidate) []any {
	q.appendNewlineAndIndent(indent)
	q.WriteString("(")
	for i, c := range candidates {
		if i > 0 {
			q.appendNewlineAndIndent(indent + 1)
			q.WriteString("OR")
		}
		args = q.attrBuilder.appendComparison(q, indent+1, args, c.level, expression.OpEq, c.tav)
	}
	q.appendNewlineAndIndent(indent)
	q.WriteString(")")
	return args
}

// collectMetadataKeys adds to keys every attribute key of predicate whose lowering reads the
// metadata. Collecting them across the whole tree avoids one attribute_metadata query per
// condition on a cold cache.
func collectMetadataKeys(predicate *expression.Call, keys pcommon.Map) {
	switch predicate.Op {
	case expression.OpAnd, expression.OpOr, expression.OpNot:
		for _, arg := range predicate.Args {
			if child, ok := arg.(*expression.Call); ok && child != nil {
				collectMetadataKeys(child, keys)
			}
		}
	case expression.OpExists, expression.OpNe, expression.OpNotIn:
		if len(predicate.Args) == 0 {
			return
		}
		if ref, ok := predicate.Args[0].(*expression.AttributeRef); ok {
			keys.PutStr(ref.Key, "")
		}
	case expression.OpEq, expression.OpIn:
		if len(predicate.Args) != 2 {
			return
		}
		ref, ok := predicate.Args[0].(*expression.AttributeRef)
		if !ok {
			return
		}
		switch v := predicate.Args[1].(type) {
		case *expression.AnyValue:
			keys.PutStr(ref.Key, "")
		case *expression.List:
			if v != nil && v.Type == "" {
				keys.PutStr(ref.Key, "")
			}
		default:
			// A typed constant names its own column and needs no metadata.
		}
	default:
		// Every other operator either has no sub-predicates to walk into or names no
		// attribute this collection pass cares about; filterCondition is what
		// refuses an operator this capability declaration does not cover.
	}
}

// untypedAttributeCandidates resolves an untyped constant against the metadata already looked
// up for its tree, restricted to levels rather than always searching every one metadata reports.
// When no type that the metadata reports for the key at the levels reads the constant, the
// constant is compared with the string group of each level. A key without metadata takes that
// path, and a span inserted before the metadata views existed, or into a schema without them,
// can store such a key.
func untypedAttributeCandidates(
	metadata attributeMetadata,
	key string,
	levels []expression.Level,
	raw string,
) []attributeCandidate {
	var candidates []attributeCandidate
	for _, level := range levels {
		for _, t := range attributeTypesForLevel(metadata[key], level) {
			tav, ok := untypedEqualityValue(key, raw, t)
			if !ok {
				continue
			}
			candidates = append(candidates, attributeCandidate{level, tav})
		}
	}
	if len(candidates) == 0 {
		return typedAttributeEqCandidates(key, levels, pcommon.ValueTypeStr, raw)
	}
	return candidates
}

// untypedEqualityValue reads the text of an untyped constant as valueType, for an equality
// with the values of that type. It reports false when no value of that type can equal the
// constant. That is so for bytes, a map and a slice, which equal no scalar, although the
// attribute is present (RFC 0005 §5.3). An int equals only a constant that strconv.ParseInt
// reads in base 10, so 200.0 equals a double and no int.
func untypedEqualityValue(key string, raw string, valueType pcommon.ValueType) (typedAttributeValue, bool) {
	if attributeTypeOf(valueType) == AttributeTypeComplex {
		return typedAttributeValue{}, false
	}
	tav, err := parseStringToTypedValue(key, pcommon.NewValueStr(raw), valueType)
	return tav, err == nil
}

// appendAttributeExists ORs, across levels, the condition that the level has an attribute with
// the key, wrapped in parentheses so the disjunction survives nesting. A level at which the
// metadata reports no type for the key is left out, and the condition is false when that
// leaves no level.
func (q *sqlBuilder) appendAttributeExists(
	indent int,
	args []any,
	metadata attributeMetadata,
	key string,
	levels []expression.Level,
) []any {
	q.appendNewlineAndIndent(indent)
	q.WriteString("(")
	isFirst := true
	for _, level := range levels {
		// The metadata reports the types in no fixed order, and the order by name gives one
		// filter the same SQL on every search.
		valueTypes := slices.SortedFunc(
			slices.Values(attributeTypesForLevel(metadata[key], level)),
			func(a, b pcommon.ValueType) int { return strings.Compare(a.String(), b.String()) },
		)
		if len(valueTypes) == 0 {
			continue
		}
		if !isFirst {
			q.appendNewlineAndIndent(indent + 1)
			q.WriteString("OR")
		}
		isFirst = false
		args = q.attrBuilder.appendExists(q, indent+1, args, level, key, valueTypes)
	}
	if isFirst {
		q.appendNewlineAndIndent(indent + 1)
		q.WriteString("false")
	}
	q.appendNewlineAndIndent(indent)
	q.WriteString(")")
	return args
}

// appendNegatedAttributeCandidates writes the condition that the ne and not_in operators
// share: the attribute is present at one of the levels and none of the candidates holds. A bare
// NOT around the equality would also match a span that lacks the attribute, which only the
// boolean not operator may do (RFC 0005 §5.3). A candidate on a hoisted column or in the map
// layout compares the first value of a key that a span carries more than once, so the
// condition holds for such a span when only a later value is equal.
func (q *sqlBuilder) appendNegatedAttributeCandidates(
	indent int,
	args []any,
	metadata attributeMetadata,
	key string,
	levels []expression.Level,
	candidates []attributeCandidate,
) []any {
	q.appendNewlineAndIndent(indent)
	q.WriteString("(")
	args = q.appendAttributeExists(indent+1, args, metadata, key, levels)
	q.appendNewlineAndIndent(indent + 1)
	q.WriteString("AND NOT")
	args = q.appendAttributeCandidates(indent+1, args, candidates)
	q.appendNewlineAndIndent(indent)
	q.WriteString(")")
	return args
}

// buildExistsCondition lowers exists. An attribute exists when a typed group of its level
// holds the key. A mapped built-in field is a column that each span row fills, so exists on
// one is true unless the span can lack the field.
func (q *sqlBuilder) buildExistsCondition(
	indent int,
	args []any,
	metadata attributeMetadata,
	predicate *expression.Call,
) ([]any, error) {
	if len(predicate.Args) != 1 {
		return nil, errArity(predicate)
	}
	switch ref := predicate.Args[0].(type) {
	case *expression.FieldRef:
		mapping, ok := builtinFieldColumns[ref.Level][ref.Name]
		if !ok {
			return nil, errUnsupportedField(*ref)
		}
		q.appendNewlineAndIndent(indent)
		q.WriteString(mapping.presenceSQL())
		return args, nil
	case *expression.AttributeRef:
		levels, err := attributeLevelsToSearch(ref.Level)
		if err != nil {
			return nil, err
		}
		return q.appendAttributeExists(indent, args, metadata, ref.Key, levels), nil
	default:
		return nil, fmt.Errorf("%w: %q tests a field or attribute", tracestore.ErrFilterInvalid, predicate.Op)
	}
}

// buildMembershipCondition lowers the in and not_in operators. On an attribute, the in
// operator is the disjunction of the equalities with each element, so that it matches whatever
// the eq operator matches (RFC 0005 §5.4), and the not_in operator follows the rule of ne.
func (q *sqlBuilder) buildMembershipCondition(
	indent int,
	args []any,
	metadata attributeMetadata,
	predicate *expression.Call,
) ([]any, error) {
	if len(predicate.Args) != 2 {
		return nil, errArity(predicate)
	}
	list, ok := predicate.Args[1].(*expression.List)
	if !ok || list == nil || len(list.Values) == 0 {
		return nil, fmt.Errorf("%w: %q takes a list with at least one element", tracestore.ErrFilterInvalid, predicate.Op)
	}
	switch ref := predicate.Args[0].(type) {
	case *expression.FieldRef:
		return q.buildFieldMembership(indent, args, predicate.Op, *ref, list)
	case *expression.AttributeRef:
		constants := make([]expression.Expression, 0, len(list.Values))
		for _, element := range list.Values {
			constant, err := tracestore.ReadFilterElement(list, "", element)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", tracestore.ErrFilterInvalid, err)
			}
			constants = append(constants, constant)
		}
		return q.buildAttributeMembership(indent, args, metadata, *ref, constants, predicate.Op == expression.OpNotIn)
	default:
		return nil, fmt.Errorf("%w: %q tests a field or attribute against a list", tracestore.ErrFilterInvalid, predicate.Op)
	}
}

// buildAttributeMembership lowers the test that the attribute equals one of the constants,
// which is the eq operator for one constant and the in operator for a list. When isNegated is
// set it lowers the ne or the not_in operator.
func (q *sqlBuilder) buildAttributeMembership(
	indent int,
	args []any,
	metadata attributeMetadata,
	ref expression.AttributeRef,
	constants []expression.Expression,
	isNegated bool,
) ([]any, error) {
	levels, err := attributeLevelsToSearch(ref.Level)
	if err != nil {
		return nil, err
	}
	var candidates []attributeCandidate
	for _, constant := range constants {
		constantCandidates, err := attributeEqCandidates(metadata, ref.Key, levels, constant)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, constantCandidates...)
	}
	if isNegated {
		return q.appendNegatedAttributeCandidates(indent, args, metadata, ref.Key, levels, candidates), nil
	}
	return q.appendAttributeCandidates(indent, args, candidates), nil
}

// buildFieldMembership lowers in and not_in on a built-in field onto its column, with each
// element read as the type of the field.
func (q *sqlBuilder) buildFieldMembership(
	indent int,
	args []any,
	op expression.Operator,
	ref expression.FieldRef,
	list *expression.List,
) ([]any, error) {
	mapping, ok := builtinFieldColumns[ref.Level][ref.Name]
	if !ok {
		return nil, errUnsupportedField(ref)
	}
	for _, element := range list.Values {
		constant, err := tracestore.ReadFilterElement(list, mapping.fieldType, element)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", tracestore.ErrFilterInvalid, err)
		}
		value, err := builtinFieldValue(mapping.fieldType, constant)
		if err != nil {
			return nil, err
		}
		args = append(args, value)
	}
	membershipSQL := " IN (?" + strings.Repeat(", ?", len(list.Values)-1) + ")"
	if op == expression.OpNotIn {
		mapping.appendNegatedCondition(q, indent, membershipSQL)
	} else {
		mapping.appendCondition(q, indent, membershipSQL)
	}
	return args, nil
}

func attributeTypesForLevel(lt attrTypes, level expression.Level) []pcommon.ValueType {
	switch level {
	case expression.LevelResource:
		return lt.resource
	case expression.LevelScope:
		return lt.scope
	case expression.LevelEvent:
		return lt.event
	case expression.LevelLink:
		return lt.link
	default: // expression.LevelSpan
		return lt.span
	}
}

func errArity(predicate *expression.Call) error {
	return fmt.Errorf("%w: %q cannot take %d arguments", tracestore.ErrFilterInvalid, predicate.Op, len(predicate.Args))
}

func errUnsupportedLevel(level expression.Level) error {
	return fmt.Errorf("%w: it does not index the %q level", tracestore.ErrFilterUnsupported, level)
}

func errUnsupportedField(ref expression.FieldRef) error {
	return fmt.Errorf("%w: it does not support the built-in field %q of the %q level",
		tracestore.ErrFilterUnsupported, ref.Name, ref.Level)
}

// errTypedConstant refuses a constant whose Go type this lowering does not handle for the
// position it appeared in: an explicitly typed constant of the wrong kind for the field or
// attribute it compares, or a constant type this backend does not lower at all yet.
func errTypedConstant(value expression.Expression) error {
	return fmt.Errorf("%w: %s declares a type this comparison cannot use",
		tracestore.ErrFilterUnsupported, constantKind(value))
}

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
