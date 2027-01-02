// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"

	"go.opentelemetry.io/collector/pdata/pcommon"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// FulltextTokenizer is the ClickHouse tokenizer that the fulltext condition splits a stored
// value with. A text index with another tokenizer makes the condition return other rows than
// the scan, so the index of a hoisted column is defined with it and checked against it.
const FulltextTokenizer = "splitByNonAlpha"

// filterLowerings maps each operator that this reader evaluates to the function that lowers a
// predicate of that operator. It is filled in init and not in its declaration, because the
// lowerings of and, or and not call buildFilterCondition, which reads the map.
var filterLowerings map[expression.Operator]filterLowering

// filterLowering lowers predicate into a condition, appended to q at indent, and returns args
// extended with the values that the condition binds.
type filterLowering func(q *sqlBuilder, indent int, args []any, metadata attributeMetadata, predicate *expression.Call) ([]any, error)

func init() {
	filterLowerings = map[expression.Operator]filterLowering{
		expression.OpAnd:      (*sqlBuilder).buildBooleanCondition,
		expression.OpOr:       (*sqlBuilder).buildBooleanCondition,
		expression.OpNot:      (*sqlBuilder).buildNotCondition,
		expression.OpEq:       (*sqlBuilder).buildComparisonCondition,
		expression.OpNe:       (*sqlBuilder).buildComparisonCondition,
		expression.OpGt:       (*sqlBuilder).buildComparisonCondition,
		expression.OpLt:       (*sqlBuilder).buildComparisonCondition,
		expression.OpGte:      (*sqlBuilder).buildComparisonCondition,
		expression.OpLte:      (*sqlBuilder).buildComparisonCondition,
		expression.OpRegex:    (*sqlBuilder).buildRegexCondition,
		expression.OpExists:   (*sqlBuilder).buildExistsCondition,
		expression.OpIn:       (*sqlBuilder).buildMembershipCondition,
		expression.OpNotIn:    (*sqlBuilder).buildMembershipCondition,
		expression.OpSome:     (*sqlBuilder).buildSomeCondition,
		expression.OpPhrase:   (*sqlBuilder).buildTextSearchCondition,
		expression.OpFulltext: (*sqlBuilder).buildTextSearchCondition,
	}
}

// FilterCapabilities declares the part of the RFC 0005 filter model this reader evaluates
// natively: every level of attributes, and the operators that filterLowerings has a lowering
// for. The declaration is coarser than the lowering, as the elasticsearch backend's is: the
// lowering refuses an operator on a reference for which it cannot evaluate that operator,
// such as an ordered comparison on span.kind or a some operator inside another one, rather
// than approximating it.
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
// spelling. The ne operator has no entry, because its condition negates an equality. REGEXP is the operator form of the match
// function, which searches the value for a pattern in RE2 syntax.
var sqlComparisonOperators = map[expression.Operator]string{
	expression.OpEq:    "=",
	expression.OpGt:    ">",
	expression.OpLt:    "<",
	expression.OpGte:   ">=",
	expression.OpLte:   "<=",
	expression.OpRegex: "REGEXP",
}

// errorAttributeKey is the legacy error-filter spelling. At the span level it is derived from
// the OTLP status, rather than read from the span's attribute map, matching the memory and
// Elasticsearch readers. A resource attribute with this name remains an ordinary attribute.
const errorAttributeKey = "error"

// fulltextValueSQL returns the expression of the text that fulltext searches in valueSQL.
// The text index of a hoisted column is defined on the same expression, because ClickHouse
// answers a condition from a text index only when both name one expression.
func fulltextValueSQL(valueSQL string) string {
	return "lower(" + valueSQL + ")"
}

// attributeComparisonSQL returns the SQL that compares valueSQL, the expression of one
// attribute value, with one bound value. The phrase operator compares the array of the stored
// words because hasPhrase does not exist on ClickHouse 26.3, and both text-search operators
// fold the case of ASCII letters only, because ClickHouse and Go lowercase some other letters
// differently and a word would then not match its own stored text.
func attributeComparisonSQL(op expression.Operator, valueSQL string) string {
	switch op {
	case expression.OpFulltext:
		return "hasAllTokens(" + fulltextValueSQL(valueSQL) + ", ?)"
	case expression.OpPhrase:
		// ClickHouse 26.3 refuses to split a nullable value, which a hoisted column is, into an
		// array of words, even behind an IS NOT NULL test.
		return "hasSubstr(tokens(lower(assumeNotNull(" + valueSQL + "))), ?)"
	default:
		return valueSQL + " " + sqlComparisonOperators[op] + " ?"
	}
}

// lookupFilterAttributeMetadata looks up in attribute_metadata, in a single query, every
// attribute key of predicate whose lowering depends on the types that the key is stored with,
// so that one filter looks a key up once. A key with no metadata comes back absent, and the
// buildAttributeMembership function says what an equality then compares. The metadata is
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

// buildSomeCondition lowers some, which holds when one event or one link of the span
// satisfies the whole predicate (RFC 0005 §5.5). The predicate is written inside one lambda,
// so that every reference at that level reads the same event or link.
func (q *sqlBuilder) buildSomeCondition(
	indent int,
	args []any,
	metadata attributeMetadata,
	predicate *expression.Call,
) ([]any, error) {
	if len(predicate.Args) != 2 {
		return nil, errArity(predicate)
	}
	collection, ok := predicate.Args[0].(*expression.NestedRef)
	if !ok || collection == nil {
		return nil, fmt.Errorf("%w: %q quantifies over the events or the links of a span",
			tracestore.ErrFilterInvalid, predicate.Op)
	}
	arrayColumn := AttributeGroup{Level: collection.Level}.arrayColumn()
	if arrayColumn == "" {
		return nil, fmt.Errorf("%w: %q quantifies over the events or the links of a span, not over the %q level",
			tracestore.ErrFilterInvalid, predicate.Op, collection.Level)
	}
	child, ok := predicate.Args[1].(*expression.Call)
	if !ok || child == nil {
		return nil, fmt.Errorf("%w: %q quantifies a predicate, not a value", tracestore.ErrFilterInvalid, predicate.Op)
	}
	if q.quantifiedLevel == collection.Level {
		return nil, fmt.Errorf("%w: %q cannot be nested in another %q over the %q level",
			tracestore.ErrFilterInvalid, predicate.Op, predicate.Op, collection.Level)
	}
	if q.quantifiedLevel != "" {
		// Both lambdas would bind x, so a reference of the inner predicate to the outer
		// event or link would read the inner one.
		return nil, fmt.Errorf("%w: it does not evaluate %q over the %q level inside %q over the %q level",
			tracestore.ErrFilterUnsupported, predicate.Op, collection.Level, predicate.Op, q.quantifiedLevel)
	}
	q.appendNewlineAndIndent(indent)
	q.WriteString(elementLambdaOpenSQL() + "(")
	q.quantifiedLevel = collection.Level
	args, err := q.buildFilterCondition(indent+1, args, metadata, child)
	q.quantifiedLevel = ""
	if err != nil {
		return nil, err
	}
	q.appendNewlineAndIndent(indent)
	q.WriteString(")" + elementLambdaCloseSQL(arrayColumn))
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
		// Only an equality on the legacy error attribute is lowered to the status column, as the
		// Elasticsearch reader's asErrorTagEquality does; every other operator on it reads the
		// span's literal attribute.
		if predicate.Op == expression.OpEq && isErrorAttribute(*ref) {
			return q.buildErrorAttributeComparison(indent, args, predicate.Args[1])
		}
		if predicate.Op != expression.OpEq && predicate.Op != expression.OpNe {
			return q.buildAttributeOrderedComparison(indent, args, metadata, predicate.Op, *ref, predicate.Args[1])
		}
		constants := []expression.Expression{predicate.Args[1]}
		return q.buildAttributeMembership(indent, args, metadata, predicate.Op, *ref, constants)
	default:
		return nil, fmt.Errorf("%w: %q compares a field or attribute against a constant",
			tracestore.ErrFilterInvalid, predicate.Op)
	}
}

// buildFieldComparison lowers a comparison of a built-in field onto its column. Equality and
// inequality reach every mapped field. The ordered comparisons reach every field but span.kind
// and span.status, which hold words that have no order (RFC 0005 §5.4); a text field is ordered
// lexicographically.
func (q *sqlBuilder) buildFieldComparison(
	indent int,
	args []any,
	op expression.Operator,
	ref expression.FieldRef,
	valueExpr expression.Expression,
) ([]any, error) {
	mapping, err := lookupBuiltinField(ref)
	if err != nil {
		return nil, err
	}
	isOrderedComparison := op != expression.OpEq && op != expression.OpNe
	holdsWord := mapping.fieldType == expression.FieldTypeSpanKind || mapping.fieldType == expression.FieldTypeSpanStatus
	if isOrderedComparison && holdsWord {
		return nil, fmt.Errorf("%w: it does not order the built-in field %q of the %q level, so it cannot evaluate %q on it",
			tracestore.ErrFilterUnsupported, ref.Name, ref.Level, op)
	}
	value, err := builtinFieldValue(mapping.fieldType, valueExpr)
	if err != nil {
		return nil, err
	}
	switch op {
	case expression.OpNe:
		mapping.appendNegatedCondition(q, indent, " = "+mapping.placeholderSQL())
	case expression.OpEq:
		mapping.appendCondition(q, indent, " = "+mapping.placeholderSQL(), value)
	default:
		mapping.appendCondition(q, indent, " "+sqlComparisonOperators[op]+" "+mapping.placeholderSQL())
	}
	return append(args, value), nil
}

// attributeCandidates returns the conditions that a comparison of the attribute with
// valueExpr is lowered to, against metadata already looked up. An explicitly typed constant
// (StringValue, IntValue, DoubleValue, BoolValue) matches only that stored type, the same
// authoritative-type rule RFC 0005 §5.4 states; an untyped AnyValue resolves against whatever
// type(s) metadata reports the key stored at the requested level(s), and has no candidate when
// typedValue cannot read the constant as any of those types.
func attributeCandidates(
	metadata attributeMetadata,
	key string,
	levels []expression.Level,
	valueExpr expression.Expression,
	typedValue func(key string, raw string, valueType pcommon.ValueType) (typedAttributeValue, bool),
) ([]attributeCandidate, error) {
	switch v := valueExpr.(type) {
	case *expression.StringValue:
		return typedAttributeCandidates(key, levels, pcommon.ValueTypeStr, v.Value), nil
	case *expression.IntValue:
		return typedAttributeCandidates(key, levels, pcommon.ValueTypeInt, v.Value), nil
	case *expression.DoubleValue:
		return typedAttributeCandidates(key, levels, pcommon.ValueTypeDouble, v.Value), nil
	case *expression.BoolValue:
		return typedAttributeCandidates(key, levels, pcommon.ValueTypeBool, v.Value), nil
	case *expression.AnyValue:
		return untypedAttributeCandidates(metadata, key, levels, v.Value, typedValue), nil
	default:
		return nil, errTypedConstant(valueExpr)
	}
}

// isErrorAttribute reports whether ref names the legacy status-derived error attribute. An
// unqualified filter searches span and resource attributes, but the legacy error convention
// applies to it as it does to an explicitly span-level reference.
func isErrorAttribute(ref expression.AttributeRef) bool {
	return ref.Key == errorAttributeKey && (ref.Level == "" || ref.Level == expression.LevelSpan)
}

// buildErrorAttributeComparison lowers an equality on the legacy error attribute to the status
// column. The accepted values deliberately mirror the memory store: an untyped boolean spelling or
// an explicitly boolean constant. Any other scalar, such as a malformed spelling or an explicitly
// string constant, matches nothing instead of being read as a literal attribute. An operand that
// an attribute equality refuses, such as a list or a duration, is refused here too, so that a
// negation around it cannot turn a refusal into a match of every span.
func (q *sqlBuilder) buildErrorAttributeComparison(
	indent int,
	args []any,
	valueExpr expression.Expression,
) ([]any, error) {
	value, valid, err := errorAttributeValue(valueExpr)
	if err != nil {
		return nil, err
	}
	q.appendNewlineAndIndent(indent)
	if !valid {
		q.WriteString("1 = 0")
		return args, nil
	}
	operator := "="
	if !value {
		operator = "!="
	}
	q.WriteString("s.status_code " + operator + " ?")
	return append(args, "Error"), nil
}

// errorAttributeValue reads the constant compared with the legacy error attribute as a bool,
// and reports through valid whether it could. An untyped constant is read with strconv.ParseBool,
// as the memory store reads one compared with a bool value. A string, int or double constant is
// valid input that no bool equals; any other operand is refused with the error attributeCandidates
// returns for it.
func errorAttributeValue(valueExpr expression.Expression) (value bool, valid bool, err error) {
	switch v := valueExpr.(type) {
	case *expression.BoolValue:
		return v.Value, true, nil
	case *expression.AnyValue:
		value, parseErr := strconv.ParseBool(v.Value)
		return value, parseErr == nil, nil
	case *expression.StringValue, *expression.IntValue, *expression.DoubleValue:
		return false, false, nil
	default:
		return false, false, errTypedConstant(valueExpr)
	}
}

// errorStatusFingerprintTag marks the fingerprint of a query whose filter tests the legacy error
// attribute for equality, which this reader matches against the span status. A reader that read
// the attribute literally matched other spans for the same query, so a cursor taken from one of
// its pages does not continue this reader's order, and the other way round.
const errorStatusFingerprintTag = "clickhouse:error-attribute-is-status"

// errorStatusFingerprint returns the fingerprint a page token of the query is bound to. It is the
// query's own fingerprint unless filter tests the legacy error attribute for equality; then it is
// a hash of that fingerprint and errorStatusFingerprintTag, so that a token minted by a reader
// that read the attribute literally is refused as one for another query, and a token minted
// here is refused by such a reader, instead of resuming after a cursor of a different result set.
func errorStatusFingerprint(fingerprint []byte, filter *expression.Call) []byte {
	if !hasErrorAttributeEquality(filter) {
		return fingerprint
	}
	tagged := make([]byte, 0, len(errorStatusFingerprintTag)+len(fingerprint))
	tagged = append(tagged, errorStatusFingerprintTag...)
	tagged = append(tagged, fingerprint...)
	sum := sha256.Sum256(tagged)
	return sum[:len(fingerprint)]
}

// hasErrorAttributeEquality reports whether predicate holds an equality on the legacy error
// attribute anywhere in its tree.
func hasErrorAttributeEquality(predicate *expression.Call) bool {
	if predicate == nil {
		return false
	}
	if predicate.Op == expression.OpEq && len(predicate.Args) == 2 {
		if ref, ok := predicate.Args[0].(*expression.AttributeRef); ok && isErrorAttribute(*ref) {
			return true
		}
	}
	for _, arg := range predicate.Args {
		if child, ok := arg.(*expression.Call); ok && hasErrorAttributeEquality(child) {
			return true
		}
	}
	return false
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

// buildAttributeOrderedComparison lowers gt, lt, gte and lte on an attribute. A typed
// constant is compared only with the values stored in its own type (RFC 0005 §5.4), and a
// string is compared lexicographically. An untyped constant is compared with the values of
// the string, int and double types that the metadata reports for the key, each against the
// constant read as that type.
func (q *sqlBuilder) buildAttributeOrderedComparison(
	indent int,
	args []any,
	metadata attributeMetadata,
	op expression.Operator,
	ref expression.AttributeRef,
	valueExpr expression.Expression,
) ([]any, error) {
	if _, isBool := valueExpr.(*expression.BoolValue); isBool {
		return nil, fmt.Errorf("%w: %q cannot order the attribute %q against a bool, which has no order",
			tracestore.ErrFilterInvalid, op, ref.Key)
	}
	levels, err := attributeLevelsToSearch(ref.Level)
	if err != nil {
		return nil, err
	}
	candidates, err := attributeCandidates(metadata, ref.Key, levels, valueExpr, untypedOrderedValue)
	if err != nil {
		return nil, err
	}
	return q.appendAttributeCandidates(indent, args, op, op, candidates), nil
}

// untypedOrderedValue reads the text of an untyped constant as valueType, for an ordered
// comparison with the values of that type, and reports false for a type that has no order.
// When compared with int values, a constant that strconv.ParseInt reads in base 10 is read
// as an int64, as for an equality, because a float64 rounds a bound above 2^53. Any other
// number is read as a float64, because 11 is greater than 10.5 although no int equals it.
func untypedOrderedValue(key string, raw string, valueType pcommon.ValueType) (typedAttributeValue, bool) {
	switch valueType {
	case pcommon.ValueTypeStr, pcommon.ValueTypeDouble:
		return untypedEqualityValue(key, raw, valueType)
	case pcommon.ValueTypeInt:
		if tav, ok := untypedEqualityValue(key, raw, valueType); ok {
			return tav, true
		}
		number, err := strconv.ParseFloat(raw, 64)
		return typedAttributeValue{
			key:       key,
			value:     number,
			valueType: valueType,
		}, err == nil
	default:
		return typedAttributeValue{}, false
	}
}

// attributeCandidate is one (level, typed value) pair an attribute comparison is lowered to: one
// condition on that level's column of that type.
type attributeCandidate struct {
	level expression.Level
	tav   typedAttributeValue
}

// typedAttributeCandidates returns one candidate per level in levels, each holding the value
// under one declared type.
func typedAttributeCandidates(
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
// disjunction survives nesting. Each condition compares the attribute with the value of its
// candidate by op, and is reported under filterOperator. Without a candidate the condition
// is false.
func (q *sqlBuilder) appendAttributeCandidates(
	indent int,
	args []any,
	filterOperator expression.Operator,
	op expression.Operator,
	candidates []attributeCandidate,
) []any {
	q.appendNewlineAndIndent(indent)
	q.WriteString("(")
	if len(candidates) == 0 {
		q.appendNewlineAndIndent(indent + 1)
		q.WriteString("false")
	}
	for i, c := range candidates {
		if i > 0 {
			q.appendNewlineAndIndent(indent + 1)
			q.WriteString("OR")
		}
		args = q.attrBuilder.appendComparison(q, indent+1, args, c.level, filterOperator, op, c.tav)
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
	case expression.OpAnd, expression.OpOr, expression.OpNot, expression.OpSome:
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
	case expression.OpEq, expression.OpIn, expression.OpGt, expression.OpLt, expression.OpGte, expression.OpLte:
		if len(predicate.Args) != 2 {
			return
		}
		ref, ok := predicate.Args[0].(*expression.AttributeRef)
		if !ok {
			return
		}
		// An equality on the legacy error attribute is lowered to the status column instead.
		if predicate.Op == expression.OpEq && isErrorAttribute(*ref) {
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
// typedValue reads the text of the constant as one stored type, and a type that it reports
// false for is left out. A key has no candidate when the constant cannot be read as any type
// that the metadata reports for it at the levels.
func untypedAttributeCandidates(
	metadata attributeMetadata,
	key string,
	levels []expression.Level,
	raw string,
	typedValue func(key string, raw string, valueType pcommon.ValueType) (typedAttributeValue, bool),
) []attributeCandidate {
	var candidates []attributeCandidate
	for _, level := range levels {
		for _, t := range attributeTypesForLevel(metadata[key], level) {
			tav, ok := typedValue(key, raw, t)
			if !ok {
				continue
			}
			candidates = append(candidates, attributeCandidate{level, tav})
		}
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
	filterOperator expression.Operator,
	key string,
	levels []expression.Level,
	candidates []attributeCandidate,
) []any {
	q.appendNewlineAndIndent(indent)
	q.WriteString("(")
	args = q.appendAttributeExists(indent+1, args, metadata, key, levels)
	q.appendNewlineAndIndent(indent + 1)
	q.WriteString("AND NOT")
	args = q.appendAttributeCandidates(indent+1, args, filterOperator, expression.OpEq, candidates)
	q.appendNewlineAndIndent(indent)
	q.WriteString(")")
	return args
}

// buildExistsCondition lowers exists. An attribute exists when a typed group of its level
// holds the key. A built-in field exists when the span has a value of it. That is always so
// for a field of the span, the resource or the scope that cannot be absent; a field of an
// event or a link needs the span to have one, unless a some operator quantifies over its
// level.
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
		mapping, err := lookupBuiltinField(*ref)
		if err != nil {
			return nil, err
		}
		q.appendNewlineAndIndent(indent)
		q.WriteString(mapping.presenceSQL(q))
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

// buildRegexCondition lowers regex, which searches a text value for a pattern. An attribute
// matches through its string values only, because a pattern matches text.
func (q *sqlBuilder) buildRegexCondition(indent int, args []any, _ attributeMetadata, predicate *expression.Call) ([]any, error) {
	if len(predicate.Args) != 2 {
		return nil, errArity(predicate)
	}
	var pattern string
	switch patternValue := predicate.Args[1].(type) {
	case *expression.StringValue:
		pattern = patternValue.Value
	case *expression.AnyValue:
		pattern = patternValue.Value
	default:
		return nil, fmt.Errorf("%w: %q takes a constant string as its pattern", tracestore.ErrFilterInvalid, predicate.Op)
	}
	// ClickHouse reports a pattern that does not parse as a server error, so the pattern is
	// refused here as an invalid filter.
	patternTree, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil, fmt.Errorf("%w: %q takes a pattern in RE2 syntax: %w", tracestore.ErrFilterInvalid, predicate.Op, err)
	}
	// ClickHouse lets a dot match a newline, which RE2 and RFC 0005 §5.3 do not, so a pattern
	// whose dot must not match a newline is sent with the prefix (?-s), which clears the s
	// flag, the RE2 flag that lets a dot match a newline. Any other pattern is sent as written,
	// because ClickHouse reads a pattern that starts with ^ and literal text as a range of the
	// primary key, and the flag in front of it loses the range on the span name. A pattern
	// that starts with ^ and holds a dot, such as ^checkout-.*, pays that cost.
	sentPattern := pattern
	if hasDotExcludingNewline(patternTree) {
		sentPattern = "(?-s)" + pattern
	}
	switch ref := predicate.Args[0].(type) {
	case *expression.FieldRef:
		mapping, err := lookupBuiltinField(*ref)
		if err != nil {
			return nil, err
		}
		switch mapping.fieldType {
		case expression.FieldTypeString:
			mapping.appendCondition(q, indent, " "+sqlComparisonOperators[expression.OpRegex]+" ?")
			return append(args, sentPattern), nil
		case expression.FieldTypeSpanKind:
			return q.buildWordFieldRegex(indent, args, *ref, expression.SpanKinds(), pattern)
		case expression.FieldTypeSpanStatus:
			return q.buildWordFieldRegex(indent, args, *ref, expression.SpanStatuses(), pattern)
		default:
			return nil, fmt.Errorf("%w: %q matches text, and the built-in field %q of the %q level holds a %s",
				tracestore.ErrFilterInvalid, predicate.Op, ref.Name, ref.Level, mapping.fieldType)
		}
	case *expression.AttributeRef:
		levels, err := attributeLevelsToSearch(ref.Level)
		if err != nil {
			return nil, err
		}
		candidates := typedAttributeCandidates(ref.Key, levels, pcommon.ValueTypeStr, sentPattern)
		return q.appendAttributeCandidates(indent, args, expression.OpRegex, expression.OpRegex, candidates), nil
	default:
		return nil, fmt.Errorf("%w: %q matches a field or an attribute against a pattern",
			tracestore.ErrFilterInvalid, predicate.Op)
	}
}

// buildWordFieldRegex lowers regex on the span kind or the span status. Such a field holds one
// of the lowercase words of RFC 0005 §5.4, such as error, which the column stores as Error,
// so the pattern is matched here against each word and the condition is the in operator over
// the words that it matches.
func (q *sqlBuilder) buildWordFieldRegex(
	indent int,
	args []any,
	ref expression.FieldRef,
	words []string,
	pattern string,
) ([]any, error) {
	// The caller parsed the pattern, so it compiles.
	matchesWord := regexp.MustCompile(pattern).MatchString
	words = slices.DeleteFunc(words, func(word string) bool { return !matchesWord(word) })
	if len(words) == 0 {
		q.appendNewlineAndIndent(indent)
		q.WriteString("false")
		return args, nil
	}
	return q.buildFieldMembership(indent, args, expression.OpIn, ref, &expression.List{Values: words})
}

// buildTextSearchCondition lowers phrase and fulltext, which search the words of a string
// attribute for the listed words (RFC 0005 §5.3). The listed words are bound as one array,
// which ClickHouse compares with the stored words without splitting them, so a listed word
// cannot carry search syntax.
func (q *sqlBuilder) buildTextSearchCondition(indent int, args []any, _ attributeMetadata, predicate *expression.Call) ([]any, error) {
	if len(predicate.Args) != 2 {
		return nil, errArity(predicate)
	}
	ref, ok := predicate.Args[0].(*expression.AttributeRef)
	if !ok {
		return nil, fmt.Errorf("%w: %q searches the words of an attribute", tracestore.ErrFilterInvalid, predicate.Op)
	}
	list, ok := predicate.Args[1].(*expression.List)
	if !ok || list == nil || len(list.Values) == 0 {
		return nil, fmt.Errorf("%w: %q takes a list with at least one word", tracestore.ErrFilterInvalid, predicate.Op)
	}
	if list.Type != "" && list.Type != expression.ValueTypeString {
		return nil, fmt.Errorf("%w: %q takes a list of strings, not of %q", tracestore.ErrFilterInvalid, predicate.Op, list.Type)
	}
	levels, err := attributeLevelsToSearch(ref.Level)
	if err != nil {
		return nil, err
	}
	lowercaseWords := make([]string, 0, len(list.Values))
	for _, word := range list.Values {
		lowercaseWords = append(lowercaseWords, lowerASCII(word))
	}
	candidates := typedAttributeCandidates(ref.Key, levels, pcommon.ValueTypeStr, lowercaseWords)
	return q.appendAttributeCandidates(indent, args, predicate.Op, predicate.Op, candidates), nil
}

// lowerASCII lowercases the ASCII letters of word and leaves every other character as it is,
// which is what the lower function of ClickHouse does to the stored value.
func lowerASCII(word string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, word)
}

// hasDotExcludingNewline reports whether the pattern holds a dot that RE2 does not let match
// a newline.
func hasDotExcludingNewline(patternTree *syntax.Regexp) bool {
	if patternTree.Op == syntax.OpAnyCharNotNL {
		return true
	}
	return slices.ContainsFunc(patternTree.Sub, hasDotExcludingNewline)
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
		return q.buildAttributeMembership(indent, args, metadata, predicate.Op, *ref, constants)
	default:
		return nil, fmt.Errorf("%w: %q tests a field or attribute against a list", tracestore.ErrFilterInvalid, predicate.Op)
	}
}

// buildAttributeMembership lowers the test that the attribute equals one of the constants,
// which is the eq operator for one constant and the in operator for a list. When
// filterOperator is ne or not_in it lowers the negated test.
func (q *sqlBuilder) buildAttributeMembership(
	indent int,
	args []any,
	metadata attributeMetadata,
	filterOperator expression.Operator,
	ref expression.AttributeRef,
	constants []expression.Expression,
) ([]any, error) {
	levels, err := attributeLevelsToSearch(ref.Level)
	if err != nil {
		return nil, err
	}
	var candidates []attributeCandidate
	for _, constant := range constants {
		constantCandidates, err := attributeCandidates(metadata, ref.Key, levels, constant, untypedEqualityValue)
		if err != nil {
			return nil, err
		}
		// A span inserted before the metadata views existed, or into a schema without them,
		// can store a key, or a type of a key, that the metadata does not report. An untyped
		// constant without a candidate is therefore compared with the string group of each
		// level.
		if untyped, isUntyped := constant.(*expression.AnyValue); isUntyped && len(constantCandidates) == 0 {
			constantCandidates = typedAttributeCandidates(ref.Key, levels, pcommon.ValueTypeStr, untyped.Value)
		}
		candidates = append(candidates, constantCandidates...)
	}
	if filterOperator == expression.OpNe || filterOperator == expression.OpNotIn {
		return q.appendNegatedAttributeCandidates(indent, args, metadata, filterOperator, ref.Key, levels, candidates), nil
	}
	return q.appendAttributeCandidates(indent, args, filterOperator, expression.OpEq, candidates), nil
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
	mapping, err := lookupBuiltinField(ref)
	if err != nil {
		return nil, err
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
	placeholderSQL := mapping.placeholderSQL()
	elementsSQL := "(" + placeholderSQL + strings.Repeat(", "+placeholderSQL, len(list.Values)-1) + ")"
	if op == expression.OpNotIn {
		mapping.appendNegatedCondition(q, indent, " IN "+elementsSQL)
	} else {
		mapping.appendCondition(q, indent, " IN "+elementsSQL, args[len(args)-len(list.Values):]...)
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
