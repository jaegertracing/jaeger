# RFC 0005: Structured Query Filters for Trace Search

- **Status:** Draft
- **Author:** Yuri Shkuro
- **Created:** 2026-06-19
- **Last Updated:** 2026-12-29

---

## Abstract

Jaeger's trace-search API filters spans by unqualified key-value tag pairs, implicitly ANDed. Each pair matches any attribute location the backend indexes, and which locations those are differs per backend. This RFC defines a **structured query-filter model** for trace search that (1) lets a predicate reference a specific attribute *level* (span / resource / scope / event / link) or a built-in *field* (duration, name, status, …), (2) composes predicates with **boolean operators** (`AND`/`OR`/`NOT`), and (3) keeps the existing unqualified tag filter working unchanged.

The model is a **fully structured AST** (proto/JSON), *not* a free-text query language, and its reach is deliberately bounded by what Jaeger's storage backends (Elasticsearch/OpenSearch, ClickHouse, Cassandra, Badger) can implement — it covers filtering and stops short of result shaping, aggregation, and trace-tree/structural queries.

---

## 1. Motivation

### 1.1 Historical context

In the OpenTracing era a span had three tag locations — `span.tags`, `span.process.tags`, and `span.logs[].fields` — and Cassandra maintained a single inverted index over all of them. Querying was cheap because the index was pre-built and undifferentiated: a tag match was a tag match, regardless of where the tag came from.

### 1.2 The OpenTelemetry data model

OTLP spans carry attributes at five distinct levels:

| Level | OTLP location | Semantic meaning |
|-------|---------------|------------------|
| Resource | `ResourceSpans.resource.attributes` | Service / host-level metadata |
| Scope | `ScopeSpans.scope.attributes` | Instrumentation library (`InstrumentationScope`) metadata |
| Span | `Span.attributes` | Per-operation metadata |
| Event | `Span.events[].attributes` | Timestamped annotations |
| Link | `Span.links[].attributes` | Cross-trace references |

(This level is OTLP's `InstrumentationScope`, carried inside `ScopeSpans`, and this RFC calls it **scope** — which is what OTLP itself calls it everywhere a user meets it: `ScopeSpans`, `Scope()`, and the `otel.scope.name` and `otel.scope.version` attributes. An earlier draft called it `instrumentation` to keep the word "scope" from doing double duty with **level**, the qualifier; that is not a real ambiguity, because the field is named `level` and carries the value — `"level": "scope"` — see §5.1.)

### 1.3 The performance problem

When a user queries `http.status_code=500`, an unqualified backend must fan the query out across every attribute level it indexes with OR logic. In ClickHouse a key with no recorded metadata expands to five separate `arrayExists()` calls (three top-level columns, two nested within event/link arrays), each scanning a typed Map column; when the `attribute_metadata` view already knows the key, ClickHouse restricts the fan-out to the levels and types it was actually seen at (§8, Option D). In Elasticsearch each unqualified tag expands to a `bool.should` across the field locations, increasing sub-query count and reducing cache effectiveness. The cost is paid on every attribute of every search, even though the user almost always knows which level they mean.

### 1.4 The semantic problem

The unqualified API cannot express intent. "Find spans where the *span* has `deployment.environment=staging`" and "find spans whose *resource* has `deployment.environment=staging`" are different questions — the first finds spans explicitly tagged, the second finds spans emitted by services in staging — but today they are the same query. Nor can the API express `duration > 2s`, `http.status_code >= 400`, or `A OR B`: it supports only string equality, ANDed.

### 1.5 Two axes, not one

Level qualification alone is too narrow: attaching a level to each attribute leaves an API that still cannot express `OR` or `duration > 2s`. A complete answer must settle two independent axes:

- **What a predicate can reference** (the *leaf*): a level-qualified attribute, but also built-in span/trace *fields* (`duration`, `name`, `status`, …) that are not attributes at all, and an *operator* richer than equality.
- **How predicates combine** (the *composition*): equality-only conjunction is the floor; a boolean expression is the natural ceiling; aggregation and trace-tree navigation lie beyond.

This RFC designs both axes together (§3–§5) rather than adding the level qualifier alone.

### 1.6 The storage-backend landscape

Feasibility is dominated by how each backend physically stores and indexes attributes.

| Backend | Attribute storage | Level differentiation | Consequence |
|---------|-------------------|-----------------------|-------------|
| **ClickHouse** | Typed Map columns per level (`str_attributes`, `resource_str_attributes`, …) + nested arrays for events/links | Full — each level is a distinct column family | Native level filtering; a level-qualified query skips irrelevant columns |
| **Elasticsearch / OpenSearch** | Denormalized object fields (`tag.*`, `process.tag.*`) + nested arrays (`tags`, `process.tags`, `logs.fields`) | Partial — span / resource / log are distinct; no scope/event/link distinction in the v1 schema | Span/resource/event levels work; scope and link need schema evolution |
| **Cassandra** | One flat inverted index (`tag_index`) keyed by `service + key + value` | None | Cannot restrict level at query time; only the indexed levels exist at all |
| **Badger** | Flat KV tag index (span tags + process tags + log fields) | None | Same as Cassandra |

**The flat backends flatten on write, and that constrains what any query can honor.** Cassandra and Badger both index exactly three of the five levels — span attributes, resource (process) attributes, and event (log-field) attributes — merged into one undifferentiated index. Instrumentation-scope attributes are collapsed into span tags (indistinguishable), and **link attributes are dropped entirely** (the v1 model has no field for them). So a "just ignore the level and return everything" fallback is a genuine superset *only for the levels that were actually indexed* (span/resource/event). For a level the backend never indexed (link, and arguably instrumentation), widening returns the wrong set, not a superset. The best-effort contract in §7 is written to this reality: honor indexed levels, and reject (rather than silently widen) the levels that are not indexed.

---

## 2. Goals and non-goals

### Goals

- **G1 — Level-qualified attributes.** A predicate may target a single OTLP attribute level (span/resource/scope/event/link) or leave it unqualified (search the default level set — span-or-resource; §5.1).
- **G2 — Built-in fields.** A predicate may target a built-in field (`duration`, `name`, `status`, `kind`, `service`) uniformly with attributes (§5).
- **G3 — Richer operators.** Beyond equality: `ne`, `gt`, `lt`, `gte`, `lte`, `regex`, `exists`, set membership `in`/`not_in`, and the text-search pair `phrase`/`fulltext` — extensible without a second API redesign.
- **G4 — Boolean composition.** Predicates combine with `AND`/`OR`/`NOT` and nesting, including an existential quantifier (`some`) over the multi-valued event/link collections (§4 tier L2, §5.5).
- **G5 — Backward compatibility.** The existing unqualified `attributes` filter keeps working byte-for-byte; the new model is additive at every layer (public API, internal storage API, remote-storage gRPC). The new rejections it adds (mixing `filter` with a legacy field, and unsupported levels/operators/structure; §7) apply only to request shapes that did not exist before, so no previously valid request changes meaning.
- **G6 — Structured AST.** The query is a typed proto/JSON structure, machine-first, self-documenting via schema.
- **G7 — Cross-backend implementability with graceful degradation.** The initial operator set is designed to be fully supported on ClickHouse and Elasticsearch/OpenSearch; an operator added later reaches a backend through a milestone of its own (§9). Backends that cannot honor a level or operator reject that predicate rather than returning wrong results.

### Non-goals

- **A free-text query language.** No lexer/grammar for a TraceQL/SQL-like string surface. If such a surface is ever wanted it can compile *to* this AST; the AST is the contract.
- **Result shaping** — projection / `SELECT` / column selection, ordering, paging (§4 tier L3). *Deferred* rather than excluded: it extends this filter model without conflict (§4).
- **Aggregation and metrics** — `count`/`GROUP BY`/`rate()` over spans (§4 tier L4). This overlaps Jaeger's existing metrics/SPM query service and belongs there.
- **Structural / trace-tree queries** — ancestor/descendant/sibling navigation (§4 tier L5). Post-fetch only, a distinct and larger execution model deferred to a future effort (§4).
- **Storage-schema changes.** The model is designed to fit existing schemas; where a backend's schema cannot express a level (ES event/link, flat-index link), that is a documented limitation, not a schema migration mandated by this RFC. An optional sub-field that a deployment turns on for an operator it wants, such as the numeric sub-field of RFC 0015 or the text sub-field of §5.3, is a setting rather than a migration: the default schema is unchanged, and the predicate that needs the sub-field is refused where the setting is off.

---

## 3. The two design axes

The model factors cleanly into two orthogonal axes, addressed in the next two sections:

- **Composition (§4)** — *how predicates combine.* This is the "how expressive?" question, mapped as a continuum from today's flat conjunction up to a full trace query language, with an explicit decision on where Jaeger stops.
- **Predicate anatomy (§5)** — *a single predicate's operands (level-qualified attributes, built-in fields, or constants), operator, and value typing.*

They are independent: the composition tier could be chosen with or without built-in fields, and vice versa. §6 combines the two into one proto/AST.

---

## 4. Composition — the query-complexity continuum

The central design question is *how expressive should the structured filter be?* Below is the continuum from today's API to a full trace query language, calibrated against three well-known structured query systems as prior art. Jaeger targets a structured AST, so these matter only for the *expressiveness tier* each represents — not their surface syntax.

**Prior art:**

- **SQL over a flat span table** — boolean `WHERE`, projection, `ORDER BY`/`LIMIT`, `GROUP BY` aggregation. No notion of the trace tree.
- **Braintrust BTQL** — a structured, SQL-like query language (also expressible as a JSON AST): boolean filters over dotted field paths, `IN`/`LIKE`/`MATCH`, functions, `sort`/`limit`, and `dimensions`/`measures` aggregation. Document/row-oriented; no trace-tree operators.
- **Grafana TraceQL** — trace-native: scope-qualified attributes (`span.`, `resource.`, `event.`, `link.`, `parent.`, unscoped `.`), built-in span/trace fields (`duration`, `name`, `status`, `kind`, `rootName`, `traceDuration`, …), boolean field expressions, **structural operators** over the trace tree (`>>` descendant, `<<` ancestor, `~` sibling), spanset aggregation/grouping, and a metrics extension (`rate()`, `quantile_over_time()`). It occupies the top of the continuum; its structural and metrics tiers are the frontier this RFC declines.

**The expressiveness ladder** (each tier cumulative; the *Prior art* column names the system that characterizes a tier, blank where the tier is more basic than the surveyed languages):

| Tier | Capability | Prior art |
|------|-----------|----------|
| **L0** | Unqualified conjunction of `key=value` equalities, search-all-levels — **today** | — |
| **L1** | Level- or field-qualified predicates (a reference, operator, and value), still all-ANDed | — |
| **L2** | Boolean expression tree: `AND`/`OR`/`NOT` + nesting over L1 leaves, plus existential quantification (`some`) over the event/link collections | SQL `WHERE`, BTQL filter |
| **L3** | Result shaping: projection, ordering, limit/paging | SQL `SELECT/ORDER BY/LIMIT`, TraceQL `select()` |
| **L4** | Aggregation & grouping: `count/sum/avg/quantile` by field, optionally over-time | SQL `GROUP BY`, BTQL measures, TraceQL `by()`+`rate()` |
| **L5** | Structural / trace-tree operators: ancestor/descendant/sibling/child, `parent.` | TraceQL `>>`/`<<`/`~` |

**Assessment by tier** (each cell scores that tier's own added capability, not cumulative; 🟢 good · 🟡 partial · 🔴 poor):

| Criterion | L0 | L1 | L2 | L3 | L4 | L5 |
|-----------|:-:|:-:|:-:|:-:|:-:|:-:|
| User expressiveness | 🔴 | 🟡 | 🟢 | 🟢 | 🟢 | 🟢 |
| Elasticsearch/OpenSearch | 🟢 | 🟢 | 🟢¹ | 🟢 | 🟢² | 🟡³ |
| ClickHouse | 🟢 | 🟢 | 🟢 | 🟢 | 🟢 | 🟡⁴ |
| Cassandra / Badger | 🟢 | 🟡⁵ | 🔴⁶ | 🟡 | 🔴 | 🟡³ |
| AST/API surface cost | 🟢 | 🟢 | 🟢⁷ | 🟡 | 🔴 | 🔴 |
| UI builder cost | 🟢 | 🟢 | 🟡⁸ | 🟡 | 🔴 | 🔴 |
| Cross-backend uniformity | 🟢 | 🟡 | 🟡⁹ | 🟡 | 🔴 | 🟡 |

¹ ES `bool` query (`must`/`should`/`must_not`) nests arbitrarily, and its `nested` query is what would evaluate the `some` existential (§5.5) — the mechanism is there, but the Elasticsearch lowering does not implement correlated matching yet and declares no `some`, so a filter carrying one is refused on that backend until it does. ² ES aggregations exist but overlap Jaeger's metrics/SPM path. ³ structural operators are evaluated *post-fetch* — the query service assembles each candidate trace and checks ancestor/descendant/sibling in memory — so they work on any backend; but no Jaeger schema encodes the trace tree, so they cannot be pushed into storage to prune candidates, which makes them **inefficient at scale, not infeasible**. ⁴ ClickHouse could additionally push some structural checks into a self-join within a trace partition, though not with today's schema/query builder; otherwise it is post-fetch as in ³. ⁵ superset-safe only for the levels the flat index actually contains — span/resource/event; link is unrepresentable and instrumentation indistinguishable (§1.6). ⁶ a flat inverted index has no `OR`/`NOT` and cannot evaluate the `some` existential. ⁷ L2 is not a delta in message types at all — boolean `and`/`or`/`not` are just more `op` values on the same `Call` node the conjunctive subset already uses; see §6. ⁸ the API need not wait for the UI: a builder can render the conjunctive subset first and add nesting later. ⁹ capable backends evaluate the full tree; flat backends evaluate the conjunctive subset and reject `OR`/`NOT` and `some` — the same posture they already take for unsupported operators.

**Decision — target L2 (the full boolean tree); conjunction is the subset every backend supports.**

- **L1 is not a coherent stopping point.** In SELECT/FILTER/GROUP-BY terms, L3 adds SELECT and L4 adds GROUP BY — separate clauses, principled to defer. But L1 stops *inside* the FILTER clause: it has conjunction and lacks disjunction/negation, which is no natural boundary. The complete FILTER is the boolean expression — L2.
- **The backend-uniformity concern does not favor L1.** A flat-index backend handles the conjunctive *subset* of an L2 tree exactly as it would handle L1 — walk the ANDs, reject anything containing `OR`/`NOT`. So L1 buys the weak backends no simplicity; it only removes power from ClickHouse and ES/OS, the backends that motivate this RFC. L1 is L2 with the boolean `op` values removed from the vocabulary — the same message types, a shorter operator set.
- **API expressiveness is decoupled from UI expressiveness.** The API can be L2 while the UI ships only a conjunctive-subset builder and adds nested groups later.
- **Stopping at L1 would cost two API changes** to the same surface and leave a flat predicate-list field as legacy baggage beside the legacy `attributes` map.

So the proposed filter API is the **L2 boolean expression tree** (§6). "L1" is retained only as a *capability tier* — the conjunctive subset that every backend, including the flat ones, supports. **L3 is deferred**: it is awkward against Jaeger's whole-trace result model, and its projection piece is inert until L4 exists (its ordering and paging are not). **L4 is excluded**: it belongs to the metrics/SPM subsystem and its own RFC. **L5 is excluded too, though not for infeasibility**: structural predicates can be evaluated post-fetch on any backend by assembling each candidate trace, but that is a distinct fetch-then-filter execution model that cannot prune in storage, is inefficient at scale, and is a large surface, so it is deferred as a separate effort. One nuance sits inside the backends, not the API: a pure conjunction admits a fast all-predicates-pushdown path, while a tree with `OR` needs fuller evaluation.

**Why the excluded tiers are bounded, not dead ends.** The deferred tiers extend this RFC's `Expression` rather than replace it: L3 (projection) and L4 (aggregation) add sibling clauses over the same node (a projection is a list of expressions, a group key an expression, an aggregate a `Call`), and L5 (structural) wraps it as an outer query over sets of spans whose per-set filter is an `Expression`. The only capabilities the current shape could not grow into are set membership over a list (already handled by `in`/`not_in` + `List`, §6.1) and a parent-scope modifier (a level flag, belonging with the deferred structural tier); everything else is a pure addition to the open `op`/`type` vocabularies or the `Call` node (further operators like `not_regex` and arithmetic, aggregates, semantic literal types).

---

## 5. Predicate anatomy — operands, operators, and value types

A predicate is a `Call` (§6.1): an **operator** (§5.3) applied to **operand** expressions. Each operand is either a *reference* — a value on the span or trace, identified by its level, name, and whether it is an attribute or a built-in field (§5.1–§5.2) — or a *constant* (a scalar, or a list for `in`/`not_in`). The operands are the same kind of thing, so neither side is privileged: the everyday `reference op constant` shape (`span.http.status_code = 500`) and a `reference op reference` shape (`span.a > span.b`) are equally expressible. A constant carries an optional **type** (§5.3–§5.4) telling the backend how to interpret it.

### 5.1 References: three kinds, each its own term

A **reference** names a value to read off the span or trace, and there are exactly three kinds of them. An **attribute reference** names an entry in an attribute map, by key, at a level or with no level at all. A **field reference** names a built-in field of a level (§5.2). A **nested reference** names a span's events or links collection, and is only meaningful as the first operand of `some` (§5.5). We call the qualifier **level**, not "scope", so it never overloads OTLP's `InstrumentationScope`.

Each kind is a distinct term in the AST rather than one `Reference` message distinguished by a flag and a sentinel. An earlier draft used a single message carrying a `level`, a `name` and an `attr` boolean, which made two spellings mean the same thing — the flag is meaningless without a level, since an unqualified reference is always an attribute — and made "the whole collection" an empty `name` that is significant in exactly one operator position. A validator has to reject both of those states, where a type system could have prevented them from arising, and every visitor, converter and interceptor then has to remember which bits are meaningful where. Three terms cost three arms in the oneof and give exhaustive cases instead (§6.1), and let `some` declare that its first operand *is* a collection.

The five explicit `level` values name the OTLP attribute maps of §1.2 — `span`, `resource`, `scope` (OTLP's `InstrumentationScope`), `event`, and `link` — and an empty `level` defaults to span-or-resource.

Separate terms are also what disambiguates a built-in field from an attribute that happens to share its name: a field reference to `span.duration` is the span's duration, while an attribute reference to `span` / `duration` is a span attribute *named* `duration`. An attribute reference with no level is the unqualified span-or-resource search; a field reference has no unqualified form, because a built-in field belongs to a level by definition.

The empty-level default means span-or-resource attributes rather than "all five", a deliberate choice for the new `filter` model: span and resource (process) attributes are the tags reliably indexed across every backend, so this default covers the high-value common case without paying to scan levels that are unindexed or costly.

The default matches api_v3's *documented* contract — its `attributes` field already says a tag is "matched against span and resource attributes." What it does not match is the backends' *implemented* behavior, which generally searches more: ClickHouse ORs across every level a key was seen at (all five when it has no recorded metadata; §1.3), and Elasticsearch across its indexed span/resource/event locations. So the default follows the spec while those backends over-search, and for a *positive* predicate a backend that scans more simply returns a superset (§1.6). A negated one is different, and §5.3 states the rule: `ne` and `not_in` ask for spans that hold the reference and hold nothing matching, so a value recorded at a level the query never named removes a result rather than adding one — an unqualified `ne(x, "foo")` meant for span-or-resource scope loses every span whose *event* carries `x=foo`. A backend that cannot restrict an unqualified reference to the levels the default names refuses a negated predicate over one instead of answering it wider. The legacy `attributes` map keeps its existing behavior unchanged; the span-or-resource default applies only to an empty `level` in the new `filter` field.

Further levels are future enhancements — a `trace` level for whole-trace fields (`traceDuration`, `rootName`), or `parent.` for the parent span's attributes. Neither is answerable today: no Jaeger backend stores a trace-level entity, so a whole-trace predicate needs the trace assembled first (§9). The level is carried as a string rather than a proto enum (§6.2), so adding one is additive on the wire — but the accepted values are closed and a new one arrives by a versioned IDL change (§7), not by a backend announcing it.

### 5.2 Built-in fields

Much of what users filter on is not an attribute at all but a **built-in field** — a value the data model defines directly, not an attribute-map entry. A field reference names one by giving a level and the field's name (§5.1). Built-in fields exist at every level, not just the span, and the vocabulary is **closed**: the table below is what a query may name today, the field registry in jaeger-idl's `query/expression/v1` package is where it is written down, and a name outside it is refused rather than passed to a backend to interpret (§7). It grows by a versioned IDL change, which is additive.

| `level` | Built-in fields | Today in Jaeger's API |
|---------|-----------------|-----------------------|
| `span` | `traceID`, `spanID`, `parentSpanID`, `traceState`, `name`, `kind`, `startTime`, `endTime`, `status`, `statusMessage`, `duration` | `duration_min`/`max`, `operation_name`, `span.kind` tag, `error=true` tag |
| `resource` | `service`, `schemaURL` | `service_name` field |
| `scope` | `name`, `version`, `schemaURL` | not expressible |
| `event` | `name`, `time`, `timeSinceStart` | not expressible |
| `link` | `traceID`, `spanID`, `traceState` (the linked trace's, not the linking span's) | not expressible |

The value of folding these into references is *uniformity*: `span.duration > 2s`, `span.status = error`, and `span.http.method = GET` are all the same shape (a predicate over a reference), instead of three unrelated mechanisms (a dedicated duration field, a magic `error` tag, and a tag map). It also makes queries expressible that are impossible today (`event.name`, `link.traceID`, `span.startTime`). The dedicated top-level query fields (`service_name`, `operation_name`, the paired `duration_min`/`duration_max`) and the legacy `attributes` map remain supported for backward compatibility but are **mutually exclusive with `filter`** (§7): a legacy request uses them, and the query service normalizes them into built-in-field predicates internally, while a `filter` request expresses `service`, `name`, and `duration` as references directly. Either way a backend sees one filtering model rather than a growing mix of scalar fields *plus* `attributes` *plus* `filter`.

Each built-in field also declares its **type**, which is what lets a constant compared against it be parsed and refused when it is malformed: `span.duration > "not-a-duration"` is rejected at the query boundary rather than passed to a backend to interpret. The declared types are the ones the fields actually hold — a duration, a timestamp, an ID, a status, a span kind, a string, an integer — and they are what §5.4's constants are checked against. An arbitrary attribute declares nothing, because only storage knows how it was written, so a constant compared against one is left as it was given.

The built-in-field names are a **closed vocabulary, enumerated per level** and checked when a filter is validated. Which fields a query may name is part of the query API, not of each backend: a caller writes one query against Jaeger rather than a different one per storage backend, so a name outside the enumeration is refused up front instead of being passed down for a backend to interpret or ignore. Which of the valid fields a given backend can *serve* is a separate question, answered partly by the capabilities it declares and partly by the reader itself (§7). The enumeration is additive — a level gains fields as they are defined — and it names the derived values people filter on alongside the ones OTLP stores: `span.duration` from the two timestamps, `event.timeSinceStart` from the event's offset into its span, and `resource.service` from the `service.name` attribute Jaeger reads as identity rather than metadata. The names are camelCase (`startTime`, `timeSinceStart`, `traceID`) because that is how proto3 JSON renders a message field, and api_v3's own query parameters are already named that way — the [HTTP query parser](../../cmd/jaeger/internal/extension/jaegerquery/internal/apiv3/query_parser.go) calls `query.serviceName`, `query.startTimeMin`, and `query.startTimeMax` its "Canonical camelCase query params matching proto3 JSON encoding". So a built-in field name reads like the rest of the JSON surface a caller already writes, and since OTLP's own JSON encoding follows the same proto3 JSON mapping, camelCase is also what an OTLP JSON payload looks like. An initialism keeps its capitals — `traceID`, where proto3 JSON would render `traceId` — which is the one point at which the vocabulary reads as Go rather than as JSON. The snake_case operator vocabulary (`not_in`) does not contradict this, because an operator is a *value*, not a field name. A constant compared against a field is written the way that field's values are written: a duration in Go duration syntax (`2s`, `50us`; §5.3), and a timestamp in RFC 3339 with nanosecond precision, which is what api_v3 already accepts for the query's own time range. Whole-trace fields (`traceDuration`, `rootName`) wait on a future `trace` level (§5.1). The event- and link-level fields interact with correlated matching (§5.5), since a span has many of each.

### 5.3 Operators and value typing

The operator set is `eq`, `ne`, `gt`, `lt`, `gte`, `lte`, `regex`, `exists`, set membership `in`/`not_in` (whose right operand is a `List`, §6.1), and the two text-search operators `phrase` and `fulltext`.

**What each operator requires of its operands.** These are properties of the query's meaning, not of any backend's ability to serve it. A backend that cannot answer one faithfully declares the operator unsupported (§7); it does not get to answer a different question instead.

| Operator | Operands | Means |
| --- | --- | --- |
| `and`, `or` | two or more predicates | the predicates hold together, or at least one holds |
| `not` | one predicate | the predicate does not hold |
| `eq`, `ne` | two operands holding the same kind of value | the two values are equal |
| `gt`, `lt`, `gte`, `lte` | two operands holding the same kind of value, which has an order | ordered comparison (below) |
| `regex` | a reference that holds text, and a string | the value matches the expression |
| `phrase` | an attribute reference and a list of words | the attribute's value contains the words, adjacent and in that order (text search, below) |
| `fulltext` | an attribute reference and a list of words | the attribute's value contains every one of the words, in any order (text search, below) |
| `exists` | a reference | the value is present at all |
| `in`, `not_in` | a reference and a list | the value is, or is not, one of the list's elements |
| `some` | a collection and a predicate | one element of the collection satisfies the predicate (§5.5) |

**A comparison constrains the values, not the operands.** Both sides have to hold the same kind of value — a number, a duration, an instant, text — so `eq(span.duration, span.name)` is refused: a duration and a name are not the same kind of value. How many of the operands are references does not enter into it: `span.startTime < span.endTime` compares two instants, `attr("queue.depth.after") > attr("queue.depth.before")` compares two attributes, and an attribute holds whatever storage wrote there, which is compatible with anything. A constant that declares no type is likewise unconstrained, so it takes its kind from the other operand. Two constants are a comparison too: `1 == 1` asks nothing about the span, but there is nothing wrong with it, and a backend that cannot lower it refuses it as unsupported rather than the query service calling it invalid.

When one operand is a reference, the query service puts it first — swapping the operands and reversing an ordered operator, which asks the same question — so a caller may write the constant on the left and everything downstream still reads one shape (§7).

The ordering row is the one worth stating explicitly, because it is where a backend can quietly answer something else. An ordered comparison runs within a single domain: numbers against numbers, durations against durations, instants against instants, and text against text, lexicographically — `span.name > "m"` asks for the names that sort after it. So `span.duration > "2s"` and `attr("size") > 500` are numeric comparisons, and a backend that compares them as text — so that `"9"` exceeds `"500"` — is answering wrongly rather than differently. Whether an untyped attribute is stored as an integer or a double is still storage's to resolve; that the comparison is ordered is not. Two kinds of value have no ordering at all, and an ordered comparison over either is refused rather than lowered: a boolean, and the two word-valued fields `span.status` and `span.kind`. Which span kinds sort after `server` is not a question about span kinds. Those two fields do hold *text*, though, which is a separate question from having an order: `span.kind` compares against a string and belongs in a list of strings; what it lacks is anything to sort within. A constant that declares no type, and an attribute, are unconstrained — nothing has said yet what either holds — so each takes its domain from the other operand, and a duration compared against a bare number is refused because those two domains do not meet.

A pattern matches text, so its subject is a string field, one of the word-valued fields, or an attribute, whose stored form only storage knows; a duration or a timestamp field is refused, because nothing here says what text the pattern would be matched against. The pattern itself is **RE2 syntax**, matched anywhere in the value unless it anchors itself and case-sensitively unless it folds case, and it is parsed at the query boundary so one that will not parse is refused there rather than by whichever backend received it. A backend whose engine reads another dialect does not send the text as written: it writes its engine's syntax from the parsed tree, which carries the meaning of the pattern rather than its spelling, so a Perl shorthand such as `\d`, a case fold over the whole pattern or over one branch of it, and a non-capturing group all reach the engine as the construct they stand for. Lucene, which Elasticsearch and OpenSearch run, is such an engine. It matches a whole term, so the backend wraps the pattern in wildcards and lowers an anchor at either end by leaving out the wildcard on that side; it has no anchor syntax, so an anchor anywhere else in the pattern, `^GET|^POST` among them, is refused at the boundary for every backend, and `^(GET|POST)` says the same thing. The one case switch Elasticsearch exposes covers the whole query and does not fold a range, so the backend writes each folded letter as the set of its case equivalents instead, the Kelvin sign for `k` and the long s for `s` among them, which is what RE2 folds. Writing a class out makes the pattern longer, about four times for a folded pattern and to several thousand characters for a Unicode class such as `\pL`, and Elasticsearch caps a regexp at `index.max_regex_length`, 1000 characters by default, so such a pattern is rejected by the engine rather than refused at the boundary, as is one whose automaton exceeds the engine's determinization budget, such as a repetition counted in the hundreds. Its `.` matches a newline where RE2's does not, so the backend writes `.` as the class of every character but a newline. The multi-line anchors that `(?m)` produces are refused at the boundary, because a value is matched as a whole rather than line by line, and an engine without the flag would read the pattern another way. Word boundaries are refused at the boundary too, because the backends do not share them, and a backend that quietly reinterprets a pattern under its own dialect answers a different question rather than refusing one it cannot honor faithfully. A lazy quantifier is refused because it says how a match is found rather than whether one exists, which is the only question a filter asks. The difference also runs the other way: `&`, `@`, `~`, `<n-m>`, `#` and `<identifier>` are ordinary characters in RE2, and Lucene reads them as intersection, any-string, complement, a numeric range, the empty language and an automaton, which its optional syntax leaves enabled by default. A backend whose engine has such extensions is responsible for disabling them, so that `@example.com` searches for an address rather than matching every value ending in one.

**Text search.** The `phrase` and `fulltext` operators search large attribute values such as prompts, completions and tool output, which equality and `regex` cannot usefully search. They are the one place in this model where backends differ in how they tokenize text before matching it: Elasticsearch runs the analyzer the index was created with; ClickHouse lowercases the ASCII letters of the stored value and splits it with its default tokenizer; and the memory store (M8) lowercases and splits on Unicode whitespace.

*Operands.*

- Both operators take an attribute reference and a `List` of words, one word per element. This is the same `List` term that `in` and `not_in` take (§6.1).
- The caller splits the words, because a space-separated search string would be the first step toward the free-text query language that §2 rules out. It would also invite backend-specific syntax: Elasticsearch's `simple_query_string` query, for example, reads `|`, `*` and quotes as operators, and the contract would then have to say which characters are forbidden.
- A word is a non-empty run of Unicode letters, combining marks and digits. It is at most 255 UTF-16 code units long, a constant taken from Elasticsearch and adopted for every backend so that no permitted Elasticsearch analyzer splits a listed element on length. How a backend splits a long stored word is backend-specific, as the table says. Validation refuses an empty list, an element that is not a word by that definition, which rules out whitespace, punctuation, symbols and emoji, and a list that declares a type other than string (§5.4). An undeclared type is read as string.
- This definition of a word is narrower than some tokenizers. Elasticsearch's `standard` analyzer keeps `don't` and `foo_bar` as one token, so a stored `don't` cannot be searched for at all: it cannot be listed, and listing `don` and `t` matches nothing, because the stored token is `don't`. That limit is accepted so that every backend uses the same definition.
- A built-in field as the subject is refused at validation: the operators take an attribute reference only, because a span or event name is a short identifier that `eq` and `regex` already search.

*Meaning.* The operators match words, not characters. The backend splits the stored attribute value into words, at least on ASCII whitespace, and ignores case. The operator asks whether the listed words occur among them. A listed word the backend's analyzer drops is left out of that question. `phrase` requires them adjacent and in the listed order. `fulltext` requires only that each is present, so it matches a superset of what `phrase` matches. `phrase` behaves like a quoted Google search; `fulltext` is stricter than an unquoted Google search, which may drop a word. A backend's tokenizer may split a listed word written in a script without word spaces, such as a two-ideograph Han word, and `fulltext` then matches a stored value in which the two ideographs are not adjacent; the Unicode row below leaves that to the backend. The following table splits the contract into what every backend must do and what a backend may add:

| Behavior | `phrase` | `fulltext` |
| --- | --- | --- |
| Case-insensitive for ASCII letters | required | required |
| The stored value is split into words, at least on ASCII whitespace | required | required |
| Every listed word the backend's analyzer keeps must occur in the stored value | required | required |
| Listed words adjacent and in order | required | not required |
| What a dropped word's position may hold: nothing, or any one word | backend-specific | not applicable |
| Punctuation between words (`refund-policy` for `refund policy`) | backend-specific | backend-specific |
| Unicode beyond ASCII: case folding of non-ASCII letters, word boundaries at non-ASCII spaces, and splitting a listed word in a script without word spaces | backend-specific | backend-specific |
| Splitting a stored word longer than 255 code units | backend-specific | backend-specific |
| Stemming (`refunds` for `refund`) | backend-specific | backend-specific |
| Stop-word removal (`the`, `no`, `is`) | backend-specific | backend-specific |

- A listed stop word that the analyzer drops leaves the `fulltext` conjunction and constrains nothing; for `phrase`, whether its position must be empty or may hold any one word is backend-specific.
- The required rows are the operator's meaning. ASCII whitespace is the least a backend must split on; it may split on more. The shared filter e2e suite ([`filters.go`](../../internal/storage/integration/filters.go)) requires every backend that declares an operator to meet these rows; its cases run inside each backend's own suite, with that backend's configuration.
- The backend-specific rows let a backend answer a wider question than the required rows ask; a stemming analyzer matches `refunds` where a plain tokenizer does not. Cases for these rows belong in that backend's own suite, because another backend answering differently is not a defect.
- Both operators share the backend-specific rows because they read the same indexed text. The analyzer runs when a value is written, before either operator sees it, so a deployment that chooses stemming has chosen it for phrase search too. A second sub-field with the plain tokenizer, reserved for `phrase`, would restore literal phrase matching but index every listed value twice, and these are the largest values a span carries. A deployment that wants literal phrases keeps the plain tokenizer.
- The default is the plain tokenizer: on Elasticsearch the `standard` analyzer, which lowercases, splits on word boundaries, and neither stems nor drops stop words. The Elasticsearch suite runs the shared cases with it (M9), and M10 adds a second configuration with `english` for the stemming and stop-word cases.
- The shared cases follow two rules so that they stay valid for any tokenizer. They list no stop words, because an analyzer that drops one leaves only the other words and `no refund` then matches `yes refund`. They put no punctuation next to a listed word in the stored value, because tokenizers disagree on `refund-policy` and on `policy.`.

*Lowering.* A backend never hands the list to anything that parses query syntax.

- Elasticsearch, `phrase`: a `match_phrase` over the words joined by a space, with `zero_terms_query: all`, plus an `exists` clause on the text sub-field itself. The clause is not on the keyword field, because `ignore_above` leaves a value longer than 256 characters out of the keyword index, and those long values are what text search is for. `match_phrase` has no query syntax, so the join cannot produce an operator, and a phrase whose words the analyzer all drops still requires the attribute to be present.
- Elasticsearch, `fulltext`: a `match` with `operator: and` over the words joined by a space, with `zero_terms_query: all`, plus the same `exists` clause on the text sub-field. `match` has no query syntax either, the analyzer applies to each word, a word the analyzer drops is simply absent from the conjunction, and a list whose words are all dropped still requires the attribute to be present, as the missing-reference rule below demands; whether a stored value that itself analyzes to no tokens counts as present is left to Elasticsearch, which is accepted.
- Elasticsearch, dropped words in a phrase: a stop filter keeps a position gap where it removed a word, so under a stop-word analyzer `phrase(["refund", "the", "policy"])` never matches a stored `refund policy` and does match `refund new policy`, where any one word fills the gap. Other backends may close the gap instead, which is why that row is backend-specific; the M10 stop-word cases pin Elasticsearch's behavior.
- ClickHouse lowers both operators in M3, over the stored value lowercased with `lower` and split by its default tokenizer, which splits at every ASCII character that is not a letter or a digit and keeps every other character inside its word. The lowering lowercases the listed words the same way and binds them as one array, which ClickHouse compares with the stored words without splitting them, so neither operator reads query syntax. Case is folded for ASCII letters only, because ClickHouse and Go lowercase some other letters differently, and a listed word would then not match its own stored text. `fulltext` lowers to `hasAllTokens`, and `phrase` lowers to `hasSubstr` over the array that `tokens` returns.
  - **A text index is the intended way to answer text search, and a scan of the values is the fallback.** M3 delivers the lowering and defines no text index. Without an index, both operators read every value of the rows that pass the other conditions of the filter. The statements below about what ClickHouse does with an index were tested on ClickHouse 26.3 and 26.8, and each one names its test in [Appendix A](#appendix-a-clickhouse-text-index-tests).
  - **`fulltext` uses a text index on a hoisted column and on one key of the `map` layout, with no change to the lowering, when the filter joins its condition to the other conditions with `AND`, or with `OR` to conditions that a text index answers too.** A hoisted column is a dedicated column of the `spans` table that holds a copy of one attribute, and the attribute layout decides whether the table stores a group of attributes as a map or as nested arrays of keys and values ([ClickHouse README](../../internal/storage/v2/clickhouse/README.md#attribute-layout)). A granule is a block of consecutive rows of the table, and it is the smallest part of the table that ClickHouse can leave unread. A condition uses an index when ClickHouse reads only the granules in which the index finds the words.
    - *The expression.* ClickHouse uses the index only when it is defined on exactly the expression that the condition reads: `lower(column)` for a hoisted column (T1a), and `lower(map['key'])` for one key of a map (T3). An index on the column itself is not used, because the condition applies `lower` to the column (T2a). Such an index is not used either when `lower(column)` is its preprocessor, which is the expression that a text index applies to a value before it splits the value into words (T2b). An index over all the values of a map is not used either (T4).
    - *The place of the condition in the filter.* The index narrows the rows when the condition is a conjunct of the filter (T1b). Under `not`, ClickHouse reads every granule, even a granule in which every row matches the condition (T1e, T1f). Under `or`, the index narrows the rows only when a text index answers the other operand too (T1d). When the other operand has no index, or when only the primary key answers it, ClickHouse reads every granule (T1c, T1g). The reader lowers an attribute that is not qualified with a level to the span condition joined by `OR` with the resource condition (§5.1). A filter on such an attribute therefore needs a text index on each of the two levels: on a hoisted column of that level, or in the `map` layout on the key of the group. With an index on the span level alone, ClickHouse reads every granule (T1c). The `nested` layout has no index for a group, as the next item says, so in that layout only a hoisted column gives a level its index.
    - *The tokenizer.* The index must also split a value into the same words as the scan does. `hasAllTokens` compares the listed words with the words of the stored value. With no index on the expression that it reads, `hasAllTokens` splits the value with `splitByNonAlpha`, its default. With an index, `hasAllTokens` takes the words of the value from the index, which split the value with its own tokenizer. An index with another tokenizer is therefore still used, and the condition then returns other rows than the scan. `splitByString` with no argument splits at spaces only, so its index holds `alpha-beta` as one word. The condition then does not find the words `alpha` and `beta` in a value that joins them with a hyphen (T8a). The scan finds `alpha` and `beta` in that value, and so does an index with the `splitByNonAlpha` tokenizer (T8b, T8c). Two more tests show the one word in the index at the level of the SQL: with that index the condition finds `alpha-beta` in the value, and the scan does not (T8d, T8e). Validation refuses `alpha-beta` as a listed word, because a word holds no punctuation, so no filter that the API accepts runs the condition of those two tests.
  - **No text index answers the `hasSubstr` condition of `phrase`, in any layout, and none answers `fulltext` on a group of the `nested` layout or on event attributes.** A group holds the attributes that are not hoisted, and a hoisted column has its index in both layouts, as the previous item says. No index that was tested answers those conditions (T5a–T5d for `fulltext`, T6a–T6e for `phrase`). The tests of event attributes ran on events only. The table stores link attributes in columns of the same types, and the reader emits the same condition for them, but no test ran on links. `phrase` does not lower to `hasPhrase`, because `hasPhrase` does not exist on ClickHouse 26.3, the oldest supported version, and on 26.8 it takes one constant string and not an array of words (T9a–T9c). Two conditions do use the index on `lower(column)` of a hoisted column for a phrase. The first is the `phrase` condition joined by `AND` with the `fulltext` condition over the same words. The reader emits this conjunction for a caller who writes both operators, as in `and(phrase(span.k, words), fulltext(span.k, words))`. The backend adds the `fulltext` condition itself whenever it lowers a `phrase` on a hoisted column that has a text index. The conjunction uses the index on both versions, and it counts the rows of the `phrase` condition alone: in a table where the `fulltext` condition counts 3 rows, one of which holds the words in the opposite order, the `phrase` condition counts 2 rows and the conjunction counts 2 rows (T1a, T6a, T6f). The second is `hasPhrase`, which the reader does not emit, and which uses the index on 26.8 (T9d).
  - ✅ **Text index on a hoisted column.** The configuration of a hoisted attribute defines the text index on `lower(column)` with a `text_index` section ([#10480](https://github.com/jaegertracing/jaeger/pull/10480)).
  - ✅ **`phrase` on a hoisted column that has a text index.** The backend adds the `fulltext` condition over the same words when it lowers a `phrase` on such a column, and joins the two conditions with `AND`, so that the index selects the granules that hold every word and `hasSubstr` tests the order of the words in those granules only ([#10488](https://github.com/jaegertracing/jaeger/pull/10488)).
  - **Follow-up work:** `phrase` lowers to `hasPhrase` once the oldest supported version has it. `hasPhrase` splits the string that it searches for, where M3 compares each listed word whole. The splitting changes the result only for a word that holds a character at which the tokenizer splits, such as `a-b`: that word does not match the value `a b` in M3, and it matches that value under `hasPhrase` (T9e). Validation refuses such a word, because a word holds letters, combining marks and digits only and the tokenizer splits at none of them. The difference is therefore one of the SQL, and no filter that the API accepts reaches it.

*Reach and configuration.* Which attributes a text-search operator can reach is decided by storage at query time, in the same way ordering an attribute depends on how it was indexed (§7).

- Elasticsearch (M9) indexes analyzed text beside the keyword only for a configured list of attribute keys, because analyzing and indexing large values is the cost, and the list confines it to the keys that need it. A listed key reaches the span and resource levels, the two the writer elevates (`tag.*` and `process.tag.*`). The span template also maps `scopeTag.*`, but no writer populates it. An unqualified attribute searches both levels, as §5.1 says.
- Capabilities describe the backend's code, not its configuration, so Elasticsearch declares the operator even when the key list is empty, as the reader already declares `gt` and `lt` with `indices.spans.numeric_attributes` off, and such a deployment refuses every use of the text operator at query time. The Elasticsearch suite configures the keys the shared cases search, so it is held to the positive cases. An empty key list is not a configuration the suite runs. That refusal can name the setting to turn on, which the query service's refusal of an undeclared operator cannot, and it is how a caller learns that the attribute is not searchable, since no capability message carries the key list.
- The reader refuses the operator on an unlisted attribute as unsupported (`Unimplemented`, HTTP 501, the code §7 assigns to a predicate that is valid elsewhere) with an error naming the operator and the setting. It does not search a field the mapping does not define, which would answer with nothing. The shared filter e2e suite's refusal case covers only backends that do not declare the operator; a declared backend is held to the positive cases.
- Elasticsearch stores event attributes only in the nested representation, where one `logs.fields.value` mapping is shared by every key. A text sub-field there would analyze every attribute value rather than the listed keys, unlike the numeric sub-field of RFC 0015, which costs nothing for a value that is not a number. So the nested representation carries no text sub-field, and the reader refuses a text-search predicate on an event attribute with the same `Unimplemented` error.
- The setting that lists the attributes also names the analyzer, because the analyzer is fixed when an index is created. It accepts a closed list of built-in analyzers that satisfy the required rows: `standard` and the word-based language analyzers such as `english`. The list is a design choice that keeps the sub-field's words recognizable to a caller: `keyword` is refused because it does not split at all, and `cjk` because it splits CJK text into character bigrams rather than words.
- Changing the analyzer or the key list affects only indices created afterwards; older ones keep theirs until retention removes them. This is the data gap §7 already accepts for the numeric sub-field. Its cost here is that a time range spanning both analyzers answers inconsistently across its indices.
- Because the nested mapping is shared, a key can carry the sub-field only where its values are elevated to a field of their own (`indices.spans.tags_as_fields`). Configuration that lists a key for text search without elevating it is refused at startup, so the operator cannot silently miss values left in the nested representation. The check uses the elevation settings as the writer resolves them.

The negated leaf comparisons `ne` and `not_in` are kept distinct from a boolean `not` for two reasons: they map to a backend's native negated operators (`!=`, `NOT IN`) so they push down as leaf predicates, and they stay available on backends that reject boolean nesting (§7). The general rule for a missing value: a leaf comparison (`eq`, `ne`, `gt`, `regex`, `some`, …) on an absent reference evaluates to false, and only a boolean `not` flips that. This is why `x not_in list` does not match a span lacking the attribute, whereas `not(x in list)` does; it is also what makes the De Morgan derivation of `every` in §5.5 come out right. When a reference resolves to *several* values — an unqualified attribute recorded at more than one level, a key present on both the span and its resource — a positive leaf holds when some of those values satisfies it, and a negated leaf holds when the reference is present and none of them matches. That is what §5.1 relies on when it limits level widening to positive predicates.

A constant `value` is a string on the wire and is **optionally typed** (`string`/`int`/`double`/`bool` on the `Scalar`/`List` term; §5.4). An ordered operator over operands that declare no type asks for the ordering of the values as storage holds them. A backend that does not implement an operator rejects the predicate (§7) rather than guessing.

**Units of numeric values.** For a value with an implied unit — chiefly `duration` — the wire value should carry the unit *explicitly*, in Go duration syntax (`2s`, `1h30m`), matching today's `duration_min`/`duration_max` fields, rather than a bare number in an assumed unit (which is ambiguous — nanoseconds? milliseconds?). A bare-number value (e.g. a numeric attribute like `http.response.size`) is compared numerically and carries no RFC-defined unit: the caller and the stored data share whatever unit the attribute was recorded in, exactly as today.

### 5.4 Typed values

`type` is optional on the wire for a *constant*. Omitted, it means *any type*: the backend resolves the value wherever the key lives, across every observed type, exactly as today.

**A list takes its element type from whichever source has one.** `List` carries a single type for all its elements, and that type comes from one of three places: the list declares it, the built-in field the list is compared against supplies it, or the operator fixes it. The second is the only way to write a list of durations, since the wire vocabulary has no duration type. For `in` and `not_in` against an *attribute*, neither of the first two sources applies — the list declared nothing, and an attribute declares nothing either — so the elements carry no type constraint and each is matched at whatever type it was stored. That is the same concession a lone constant beside an attribute already makes (§5.2). Where a caller does declare a type, it is authoritative exactly as it is anywhere else: a list of `int` matches integer-stored values, and a backend that cannot honor that refuses the predicate (§7). The operator is the source for text search: the list holds words, so it is read as `string` when it declares no type and refused when it declares any other (§5.3).

The tidier-looking rule — require the list to declare a type whenever it sits beside an attribute — is rejected. What that rule would buy is homogeneity: every member of the set read at one type. But homogeneity is not something a caller can meaningfully ask for here, because membership is a repeated equality and the equality beside an attribute is itself untyped. An untyped list therefore asks for a disjunction of untyped equalities, which is exactly as well-defined as the `eq` it is built from.

What the rule would cost is any way to write the predicate at all. A backend that indexes attribute values as text cannot enforce a declared type over every span holding the attribute, and honoring the declaration only where it can would answer over part of the corpus while appearing to answer over all of it. Such a backend therefore refuses a typed constant against an attribute (§7) — and that describes every backend implementing this model today. The rule would demand precisely what those backends refuse, so membership against an attribute would have no serviceable spelling.

**In the Go AST a constant is a typed node, not a string plus a hint.** The wire carries `{value, type}` because a protobuf field has to, but a consumer wants the value, not the text — a `time.Duration`, not `"2s"` to be re-parsed at every layer that touches it. So the AST has one node type per constant kind: `AnyValue`, `StringValue`, `IntValue`, `DoubleValue`, `BoolValue`, `DurationValue`, `TimestampValue`. A visitor switches on the node and has the parsed value; it never asks "is this string a duration".

This is the same choice as the three reference terms (§5.1), for the same reason: a state that cannot be represented cannot be mishandled. The rejected alternative is one `Scalar` carrying a derived type alongside its wire hint. Two problems make that worse than it looks. A derived field goes stale the moment a query interceptor rewrites the predicate it hangs off, so something has to define when annotations are invalidated. And adding derived fields silently changes what struct equality means, so every consumer that compares filters — including this project's own tests — changes behavior without a compile error. Typed nodes have neither problem, because there is nothing derived to invalidate.

**Resolution is a step, not a decode.** Decoding cannot always produce the typed node on its own: `"2s"` is a duration because it sits against `span.duration`, and the wire may carry no hint at all. So decoding produces `AnyValue` for an unhinted constant, and a resolution step rewrites it using the field's declared type (§5.2) — `AnyValue{"2s"}` against `span.duration` becomes `DurationValue`, and a value that will not parse is refused there (§7). It rewrites nodes rather than annotating them, which is what keeps it immune to the staleness above. An explicit wire hint is authoritative and needs no field to resolve against; an unhinted constant compared against an *attribute* stays `AnyValue`, because only storage knows how that attribute was written. That is also why a duration or an instant is comparable only against a built-in field that declares that type: beside an attribute there is no declared type to rebuild it from, so it would return from a round trip as an untyped constant and ask the backend a different question. Such a filter is refused, and comparing the attribute against the plain string asks that question directly.

**Status and span kind are checked against their words; IDs are not.** None of the three gets a node type of its own — a distinct type only pays once a consumer wants the parsed form, and `TraceID` in particular would force a representation decision, bytes or hex, into a package that should not depend on a trace-data library to express a query. But status and kind each hold one of a closed set of words, so a constant compared against one is refused unless it is a member, and the error names the set. A kind outside the set can never match any span, so answering that at the query boundary beats a backend returning nothing without saying why.

The words are lower case — `server`, `error` — like the operators and the levels, and unlike OTLP's own `SPAN_KIND_SERVER`, so that one vocabulary reads as one vocabulary (§6.2). What a backend stored is its own business to map.

An ID is left as a string on purpose, and the difference is worth stating: an ID nobody recorded reads exactly like one the caller is looking for, so refusing an unfamiliar one would refuse legitimate searches. A closed word set has no such ambiguity.

**Two constants that are not literal types.** An *any* value is the absence of a constraint on a constant. Whether a given attribute is stored as an integer or a double is a different question, belongs to storage, and is not represented in the AST at all: the query says what it means, and a backend that cannot answer that faithfully declares the operator unsupported rather than answering it differently (§7).

**The wire has no duration or timestamp type.** The wire `type` vocabulary is `string|int|double|bool` (§6.1), so a `DurationValue` encodes as an unhinted constant and the receiving side resolves it again from the field it sits against. The Go node type is therefore a function of the wire *and* the field registry, not of the wire alone — which is consistent with a remote peer revalidating what it was sent (§7) rather than trusting it. When a caller does set a type it is *authoritative*: the backend routes to that typed storage and matches only there, so specifying a type narrows the match and skips the metadata lookup. A query that declares `type=int` for a value stored as a string then matches nothing — the caller narrowing to the int-typed value, not a silent bug. Two facts force this "optional, authoritative when set" rule rather than a mandatory type.

**A key is legitimately multi-typed.** The same key appears with different types across services — `http.status_code` as an int from one service, a string from another — and ClickHouse's `attribute_metadata` records exactly that. Today's resolution searches all observed types and matches both. A single mandatory `type` could not express "any type" and would silently drop the others, so the forgiving any-type behavior must stay the default.

**Most backends cannot expose type metadata.** Typed authoring assistance needs a discovery API that returns each key's type(s). Only ClickHouse has one (`attribute_metadata`); ES/OS would need an expensive aggregation that does not even surface types, and the flat backends have no enumeration at all. So a mandatory type is undeliverable as good UX on most backends.

What each backend can do with `type` (🟢 good · 🟡 partial · 🔴 poor):

| Capability | ClickHouse | Elasticsearch/OpenSearch | Cassandra / Badger |
|------------|:---:|:---:|:---:|
| typed predicate evaluation | 🟢 typed columns | 🟡 `eq` is a string term; numeric `gt`/`lt` needs the tag indexed numerically (a schema question) | 🔴 string `eq` only; no numeric range |
| typed discovery API | 🟢 `attribute_metadata` | 🟡 expensive aggregation; type not exposed | 🔴 no enumeration at all |

One consequence is worth stating on top of the table: ClickHouse's `attribute_metadata` view (Option D, §8) is **not eliminated** — it resolves untyped predicates and feeds a future discovery API, so a supplied type makes the lookup *avoidable*, not obsolete. Typed queries therefore roll out immediately where the type is intrinsic — built-in fields (`duration`, `status`, `kind`) and string-`eq` attributes (today's default) — with typed predicates over arbitrary user attributes, and the discovery API, following ClickHouse-first.

### 5.5 Correlated matching over events and links

A span has one resource and one instrumentation scope, but *many* events and *many* links. So a filter that names two event fields — "an event whose `name` is `exception` **and** whose `timeSinceStart` is over 50us" — has two readings: the same event satisfies both (correlated), or one event is named `exception` and some *other* event is late (uncorrelated). The correlated reading is almost always what a user means, and a flat `and(event.name = "exception", event.timeSinceStart > 50us)` gives the uncorrelated one — each predicate matches *some* event independently.

Expressing the correlated reading needs a **quantifier that binds a single element** of the collection and evaluates a predicate against it. This is a standard construct — SQL `EXISTS (… WHERE …)`, MongoDB `$elemMatch`, Elasticsearch's `nested` query, ClickHouse's `arrayExists(e -> …, events)` — and it is the `some` operator:

```
some( <collection>, <predicate> )
```

- The first operand names the collection: a reference at `event` or `link` level with no `name` (the collection-reference case of §5.1).
- The second is a boolean predicate. **Inside it, references at the quantified level bind to the currently-bound element**; references at other levels (`span`, `resource`) bind to the enclosing span as usual. So `some(event, and(event.name = "exception", event.timeSinceStart > 50us))` reads "there is an event on this span whose name is `exception` and which fired more than 50us in" — one event satisfying both.

The binding rules are deliberately narrow for the first version, so that nothing depends on inferred shadowing:

1. `some` introduces a binding for its collection's level.
2. A reference at that level binds to the innermost active binding.
3. A reference at a *different* collection level is uncorrelated unless it sits inside its own `some`.
4. A nested `some` over the same level is **rejected**. Whether the inner one shadows the outer, and whether an inner predicate may reach back to the outer element, are questions this version does not answer — so it refuses the query rather than answering it by accident.
5. Referring to an outer collection element, when someone needs it, will require an explicit binder identifier. It must not be inferred from tree position.

`some` yields a boolean, so it composes like any other predicate — AND it with span predicates, negate it, nest it. Outside a `some`, an event/link reference keeps its uncorrelated "any element" meaning, which is all a bare `exists(event.name)` needs. The universal quantifier (*every* element matches) is not a separate operator: `every` is `not(some(c, not(p)))` by De Morgan — including the correct vacuous truth on an empty collection — so `some` is the primitive and an `every`/`all` sugar can be added later if demand appears.

Correlated matching is a **declared capability** (ADR-013, §7): ClickHouse and Elasticsearch can evaluate `some` (via `arrayExists` and `nested` respectively); a backend that cannot declares it unsupported, and the query service refuses a filter containing `some` up front rather than silently returning the uncorrelated answer.

### 5.6 Nested access into JSON-valued attributes (`json_extract`)

Some attributes hold a JSON document rather than a scalar — an LLM span's `input`/`output`, a serialized request body. A user often wants to filter on a field *inside* that document: `input.guardrails[0].is_passed = true`. The attribute key is `input`; `guardrails[0].is_passed` is a path into its value, evaluated as part of the query.

The reference model (§5.1) cannot express this. `name` is the whole attribute key and cannot also carry the path, because attribute keys legitimately contain dots (`http.status_code`), so `input.guardrails.is_passed` would be ambiguous. And reaching into a value is not *locating* a value on the span; it is *computing* a derived value from one. That is a function, so it is a `Call`:

```
json_extract( <reference>, <path> )
```

`json_extract` takes the attribute reference and a **path** — a JSONPath expression (RFC 9535: `guardrails[0].is_passed`, `[-1]` for the last element, `[*]` for any element), chosen because it is the one standard that spells positional, last, and wildcard uniformly, and each backend translates it to its own engine. This is a **future extension**, and the shape below is what it would look like rather than what this version accepts: the current vocabulary compares references and constants only, since no operator in it has a result type and there is nothing to say about what comparing one would mean (§5.3). The compared constant carries the type as usual (§5.4):

```json
{ "op": "eq", "args": [
  { "call": { "op": "json_extract", "args": [
      { "attr": { "key": "input" } },
      { "scalar": { "value": "guardrails[0].is_passed" } } ] } },
  { "scalar": { "value": "true", "type": "bool" } } ] }
```

Making it a function rather than a part of a reference term keeps a reference as "a value located on the span" and adds no new node: the recursive `Call` and `Expression` types already carry it, so no parallel function AST is needed. Adding it is not simply one more `op` name, though. An operator whose *result* is compared arrives with a signature — the arguments it takes, the type and cardinality of its result, how an array-valued result binds under `some`, how the result type survives a round trip, and which capability a backend declares to serve it — and the validator has to check that signature, which is why a capability entry naming the operator is not enough on its own (§7).

When the path targets an array rather than a leaf, the intent is usually existential — "some guardrail failed". A single-field test needs nothing new: an array-valued `json_extract` fans out over the elements, and the comparison matches if any element matches. Only the *correlated* case — two fields of the **same** element, "some guardrail with `is_passed=false` **and** `severity=high`" — needs the `some` quantifier of §5.5 over the array, `some(json_extract(ref(input), "guardrails"), …)`; there the one piece left to define is how the inner predicate names a field of the *current element* (a `json_extract` rooted at the bound element). Positional access (`[0]`) is just a path that ends at an index.

Storage feasibility is uneven, and it is the crux of the proposal. A columnar store with JSON functions and positional arrays can push most paths down; a search index can serve dotted leaf-equality cheaply but handles positional and typed access only through a query-time scan. That per-backend analysis, and a plan to measure it at scale before committing, is tracked separately. Here `json_extract` is a **proposed extension** — a future `op`, additive — not part of the initial committed operator set.

---

## 6. Proposed API

The two axes combine into one structured AST: a single, uniformly recursive **`Expression`**. An expression is either an *atom* — a reference (a level-qualified attribute or a built-in field, §5) or a constant (a scalar, or a homogeneous list for `in`/`not_in` and the text-search operators) — or a *call* applying an operator or function to argument expressions. Boolean combination (`and`/`or`/`not`), comparison (`eq`/`gt`/…), set membership, and future arithmetic/aggregation are all the same `Call` node, so `a AND b`, `span.a > span.b`, and `(a + b) > c` compose uniformly, and the expression is the one reusable term a future projection, grouping, or named function (§4 L3/L4) would operate on. The wire grammar deliberately does **not** encode value types: a constant travels as text with an optional hint, so `duration > "x"` is a type error but a valid graph — refused by validation and constant resolution rather than by the grammar, as expression ASTs conventionally are (§6.1). The Go AST the query service works on does carry types, because resolution rewrites each constant as the node for the kind of value it holds (§5.4). `level`, `op`, and the optional `type` (§5.4) are **typed string enumerations** (documented closed value sets) rather than proto enums — see §6.2 for why; the built-in-field names are a closed vocabulary enumerated per level (§5.2).

### 6.1 Proto

```protobuf
// Expression is a node in the filter AST: either an atom — a reference or a
// constant (scalar or list) — or a Call applying an operator or function to
// argument Expressions. The tree is uniformly recursive: a call's
// args are themselves Expressions, so boolean combination, comparison, set
// membership, and (later) arithmetic and aggregation are all the same shape,
// and `(a + b) > c` composes as naturally as `a AND b`.
//
// This grammar does not encode value types. A well-formed filter is an
// Expression that evaluates to a boolean; `duration > "x"` and `"a" + 3` are
// type errors but valid AST graphs — refused by the validation and resolution
// stages, not by the grammar. This keeps the node set minimal: as in most
// expression languages, type validity is a separate concern from grammatical
// structure. The Go AST those stages produce is typed (§5.4).
message Expression {
  oneof term {
    AttributeReference  attr       = 1;  // an entry in an attribute map, by key
    FieldReference      field      = 2;  // a built-in field of a level (§5.2)
    NestedReference     nested     = 3;  // the nested events or links, for `some` (§5.5)
    Scalar              scalar     = 4;  // constant: single typed value
    List                list       = 5;  // constant: homogeneous list (right arg of in / not_in, phrase, fulltext)
    Call                call       = 6;  // an operator/function applied to argument Expressions
  }
}

message AttributeReference {
  string key   = 1;  // the attribute key; required
  string level = 2;  // span|resource|scope|event|link; optional, and the only reference level that is — empty = span-or-resource (§5.1)
}

message FieldReference {
  string name  = 1;  // one of the built-in fields of `level` (§5.2); required
  string level = 2;  // span|resource|scope|event|link; required — a built-in field has no unqualified form
}

message NestedReference {
  string level = 1;  // event|link; required
}

message Scalar {
  string value = 1;
  string type  = 2;  // optional hint: string|int|double|bool; empty = any type (§5.4)
}

message List {
  repeated string values = 1;
  string type = 2;          // the type every element is read as. Empty means either that the
                            // built-in field the list is compared against supplies the type, or
                            // that the list sits beside an attribute, where nothing does (§5.4)
}

// Call applies operator/function `op` to argument Expressions. (Named Call, not
// Operation, because api_v3 already has an `Operation` message — the span
// operation-name metadata returned by GetOperations.) Arity is implied by `op`:
// `not`/`exists` are unary; `and`/`or` take two or more args; the comparisons
// and `in`/`not_in` are binary ([left, right]), as are `phrase`/`fulltext`
// ([attribute, List of words]). Because args are Expressions,
// `span.a > span.b` and `(a + b) > c` are expressible, not only `ref op scalar`;
// `in`/`not_in`, `phrase` and `fulltext` take a List as the right arg. `some` (§5.5) is the existential
// quantifier over the event/link collections — args = [NestedReference,
// predicate], with the predicate's same-level references bound to one element.
// Named scalar functions and aggregates (avg, count, coalesce, …) are future
// `op` values needing no new message — a function is just a call.
message Call {
  string op = 1;              // and|or|not | eq|ne|gt|lt|gte|lte|regex|exists|in|not_in | phrase|fulltext | some | (future: not_regex|every|add|sub|avg|count|json_extract|…)
  repeated Expression args = 2;
}

message TraceQueryParameters {
  // (Existing fields — service_name, operation_name, times, etc. — elided;
  // only the touched fields 3 and 10 are shown. 10 is the next free number.)

  // Legacy: unqualified AND-equality over the tag map. Retained unchanged.
  map<string, string> attributes = 3;

  // Structured filter: a single boolean-valued Call (an operator over argument
  // Expressions), mutually exclusive with the legacy predicate fields
  // (service_name, operation_name, duration_min/max, attributes; §7). A
  // multi-predicate conjunction is an explicit `and` call.
  Call filter = 10;
}
```

The filter is a single `Call`, not the more general `Expression`: a filter always applies a boolean operator, so the top level needs no `Expression` oneof envelope (`{"op":…}` on the wire, not `{"call":{"op":…}}`), and a single node gives one canonical way to spell a conjunction (an `and` call). The `and` wrapper for the common multi-predicate case is emitted by the builder (§6.3) or shorthand (§7), never hand-written. The full rationale and the rejected alternatives (`Expression filter`, a top-level implicit-AND list) are in §8.

**Extending the AST later.** The Go types in `jaeger-idl/query/expression/v1` are public API once released: a query interceptor holds them, and so does any third party that builds a filter. Two rules keep them extensible, because a later release may want to annotate a tree with derived information — resolved field types, an inferred result type — that this version does not carry.

*A node may gain fields.* Construct one with keyed literals, never positional ones. This is enforced rather than merely asked for: every expression node embeds an unexported marker, so an unkeyed literal will not compile outside the package. `Field` (§5.2) carries the same guard for the same reason, since its declared type is the most likely thing to grow.

*Struct equality is not semantic equality.* Two filters that ask the same question may differ in fields a later release adds, so a caller that needs to compare filters compares what `ToProto` produces, not the structs. `ToProto` writes only the fields the wire defines and never a derived annotation — that is what lets a remote peer reconstruct anything derived rather than trust what it was sent, and what stops an annotation leaking into the protocol.

### 6.2 REST/JSON encoding, and why string enumerations

Jaeger's api_v3 HTTP endpoint serializes with gogo/protobuf `jsonpb` at its defaults, so a proto *enum* would cross the wire as its full `CONSTANT_CASE` name (`"level":"ATTRIBUTE_LEVEL_SPAN"`) with no short-alias option, and proto3 enums are *open* (an unknown number is accepted, not rejected). Plain `string` fields avoid the verbosity, and the value set is still declared in the generated OpenAPI schema via the gnostic `enum` annotation, which validates it for generated clients and request validators (stricter there than an open proto enum). The closure is a schema-layer guarantee, not a proto one: the field stays a plain `string`, so at runtime an unknown `level`/`op` is caught by the backend rejecting it as *unsupported* (§7), not by the type system.

```yaml
level: { type: string, enum: [span, resource, scope, event, link] }               # the level on each reference term
op:    { type: string, enum: [and, or, not, eq, ne, gt, lt, gte, lte, regex, exists, in, not_in, phrase, fulltext, some] }  # Call.op
type:  { type: string, enum: ["", string, int, double, bool] }                               # Scalar.type: empty = any type. List.type: empty means
                                                                                             # the field it is compared against supplies the type,
                                                                                             # or the list sits beside an attribute, or the operator
                                                                                              # fixes it (text search reads it as string; §5.4)
```

Legend: 🟢 good · 🟡 partial · 🔴 poor

| Criterion | Proto enums | Typed string constants¹ |
|-----------|:-:|:-:|
| REST/UI payload ergonomics | 🔴 `ATTRIBUTE_LEVEL_SPAN` | 🟢 `"span"` |
| Schema-level validation | 🟡 open enum (unknown ints pass) | 🟢 closed enum (rejects unknowns) |
| Discoverable / self-documenting | 🟢 proto + OpenAPI | 🟢 OpenAPI `enum` + codegen |
| Operator/level extensibility | 🟢 add enum value | 🟢 add a constant |
| Generated enum type for gRPC clients | 🟢 | 🔴 bare string |

¹ `string` proto field + OpenAPI `enum` annotation.

The only thing string constants give up is a generated enum *type* for strongly-typed gRPC clients, which is acceptable for a query surface. A string also makes the refusal legible: a build that does not define `matches` can answer `unknown filter operator "matches"`, quoting what the caller actually sent. A proto3 enum carries an unrecognized value through as a bare number, so the same error could only report `7`.

The recursive `Call` shape makes the raw JSON verbose — each call carries an `args` array whose entries name their kind (`attr`/`field`/`nested`/`scalar`/`list`/`call`). Those keys are kept short: a reference appears in every predicate, so the attribute arm is `attr` rather than `attribute`, and the third is `nested` rather than `collection`. `nested` is not a storage term borrowed for the occasion — OTLP nests a span's events and links as repeated fields, and Elasticsearch's `nested` query is named after that shape rather than the reverse. That verbosity is the deliberate cost of one uniform node that expresses `ref op ref` and keeps future L3/L4 in reach; humans are not expected to author it by hand — the §7 prefix shorthand does that. Spelled out, `http.status_code = 500` and `span.duration > 2s AND http.status_code in [500,503]` are:

```
GET /api/v3/traces?query.filter={"op":"eq","args":[{"attr":{"key":"http.status_code"}},{"scalar":{"value":"500"}}]}
```
```json
{ "query": { "filter": {
  "op": "and", "args": [
    { "call": { "op": "gt", "args": [
        { "field": { "name": "duration", "level": "span" } },
        { "scalar": { "value": "2s" } } ] } },
    { "call": { "op": "in", "args": [
        { "attr": { "key": "http.status_code" } },
        { "list": { "values": ["500", "503"] } } ] } } ] } } }
```

The `filter` itself is a `Call`, written bare (`{"op":…}`); its `args` are `Expression`s, so a nested call carries the `{"call":…}` envelope. A single predicate is the filter directly (the first example); a conjunction is an `and` call over its predicates (the second). Note that nothing here carries a flag: `span.duration` is a built-in field (the default at an explicit level) and `http.status_code` is an unqualified attribute (empty level). The membership test is a single `in` call over a list, and `or`/`not` nest the same way as `and`.

An attribute reference carries its level when you qualify it — "spans whose end-user id differs between the span and its resource":

```json
{ "op": "ne", "args": [
  { "attr": { "key": "enduser.id", "level": "span" } },
  { "attr": { "key": "enduser.id", "level": "resource" } } ] }
```

And the correlated event query of §5.5 — an event named `exception` that fired more than 50us into the span — is a `some` over the `event` collection whose predicate's event-level references bind to one event:

```json
{ "op": "some", "args": [
  { "nested": { "level": "event" } },
  { "call": { "op": "and", "args": [
    { "call": { "op": "eq", "args": [
        { "field": { "name": "name", "level": "event" } },
        { "scalar": { "value": "exception" } } ] } },
    { "call": { "op": "gt", "args": [
        { "field": { "name": "timeSinceStart", "level": "event" } },
        { "scalar": { "value": "50us" } } ] } } ] } } ] }
```

### 6.3 Programmatic construction — a fluent builder

The verbose AST is comfortable for machines to *transport* but unpleasant to *assemble by hand*: a client SDK or automation that composes queries programmatically, as opposed to a human typing into a search box, should not be hand-building nested `call`/`args` dictionaries. Each language therefore gets a thin **fluent builder** that emits the §6.1 AST. It is the programmatic counterpart to the §7 prefix shorthand (the human on-ramp): a convenience layer over the same contract, not a second contract.

The principles below are what makes two such builders recognisably the same tool, and they are language-neutral — the Go builder in `internal/expression` and the Python one in `sdk/python` both follow them. What each language does with them is an implementation matter, and the details belong with the implementation rather than here.

- **The AST is the contract; the builder is a spelling of it.** A builder adds no concept the AST lacks and hides none that it has. Anything a builder can express lowers to one §6.1 tree, and a caller who needs a shape the builder does not offer can always construct the nodes directly.
- **A wrong filter should be unbuildable, not validated.** The server owns the validation rules (§7), and a copy of them in every SDK is a copy that drifts. So a builder invests in shape instead: it makes the invalid thing impossible to write, or at least impossible to write without the host language complaining. What is genuinely beyond a builder's reach — whether a backend indexes the level asked for — is left to the server, and no builder should pretend otherwise.
- **The closed vocabularies are structure, not strings.** Built-in fields, levels, and the closed value sets for `kind` and `status` are published in the IDL. A builder exposes each level's fields as members of that level, so a misspelled field is a missing member; it does not take a field name as an arbitrary string and check it later.
- **A distinction the AST draws in types, the builder draws in types.** The three reference kinds are separate messages, so they are separate builder types: an attribute reference is not interchangeable with a field reference, and the nested reference that `some` quantifies over is reachable only from the levels that have a collection. Where a language allows it, a value with no ordering carries no ordering operators.
- **Types are declared only where the AST requires them.** A `type` on a constant is authoritative (§5.4), so a builder that guesses one narrows the match, and can turn a working query into one that matches nothing. A constant therefore goes untyped unless the caller declares a type, and a list's elements follow the same rule: the builder leaves the element type empty. It leaves it empty in both of the cases §5.4 covers — when the built-in field the list is compared against would supply the type, and when the list sits beside an attribute, where nothing supplies one.

  Inferring the element type from the values is tempting, and it is the harmful move. Beside an attribute the inference is a guess about how storage wrote the value, and a backend that indexes attribute values as text refuses the declaration the guess produces (§5.4), so the caller loses the whole predicate rather than getting a narrower answer.

  Leaving the type empty is not free everywhere, because it hands the resolution to the backend. A backend that stores attribute values as text pays nothing, since every comparison there is textual anyway. A backend that stores them in per-type columns pays a lookup that a declared type would have let it skip: ClickHouse reads `attribute_metadata` to learn which typed column holds the key, then matches across each type the key has been stored at. That lookup is worth its cost, because it yields a predicate the backend can always answer.
- **Conjunction is flattened as it is built.** `and` and `or` are associative and a flat conjunction is the subset the weakest backends serve (§7), so a builder folds a same-operator argument into its parent rather than nesting, and returns a lone predicate unwrapped instead of wrapping it in a one-element `and`.
- **Idiomatic in the host language, uniform in what it emits.** Where a language has operator overloading, comparison and boolean operators are the natural spelling, with named methods for the operators it cannot overload; where it does not, methods carry everything. Two builders need not read alike. They must emit alike.


---

## 7. Backward compatibility and degradation

**Coexistence.** The legacy predicate fields keep their exact semantics, and `filter` is a new additive field that defaults to empty, so old clients are byte-for-byte unaffected. The canonical new query is **a time range plus `filter`**. The legacy predicate fields — `service_name`, `operation_name`, `duration_min`/`duration_max`, and the `attributes` map — are **mutually exclusive with `filter`**: a request is either legacy-style or filter-style, and setting a legacy predicate field alongside `filter` is rejected (`InvalidArgument`). (`start_time_min`/`start_time_max`, `search_depth`, and `raw_traces` are the envelope; they are not predicates and are always allowed.) A backend only ever sees a single filtering model, and which one depends on what it declared: the query service converts the request toward the backend it is dispatching to, rather than always toward the filter (*Converting between the two shapes*, below). This holds at all layers: public api_v3, internal storage API, and the remote-storage gRPC protocol. Because the legacy `attributes` map is same-span, a `filter` conjunction carries that same api_v3-documented semantics: a trace matches when one of its spans satisfies the whole filter, and correlation across a span's events or links uses `some` (§5.5). A backend that cannot guarantee single-span matching — a flat inverted index intersecting at trace granularity — *declares* that rather than diverging silently (the `same_span_conjunction` capability below).

**Converting between the two shapes.** Each legacy predicate field has an exact filter equivalent — `service_name` → `resource.service`, `operation_name` → `span.name`, `duration_min`/`duration_max` → a pair of inclusive `span.duration` bounds, and `attributes` → a set of unqualified equalities — so a query converts in either direction, and both conversions sit on the internal query type beside the fields they convert. The direction is not fixed, which is the part this RFC first got wrong by proposing normalization toward the filter alone: a backend that declares filter support receives the `filter`, and one that declares none receives the legacy fields, so the conversion runs toward whichever shape the receiving backend understands. Only what the legacy fields cannot carry is refused — `or`, `not`, an operator they have no form for, an attribute at a level the backend never indexed. The asymmetry is load-bearing: converting *to* the filter cannot fail, because every field has an equivalent, while converting *from* it can, which is why every refusal lives on that side. (The inclusive duration bounds use `gte`/`lte`, part of the operator set — §5.3.)

**What a query is on the way down.** A search may change shape twice: once so that a query interceptor sees every predicate in one place, and once so that storage receives the shape it evaluates. Which shape storage finally sees depends on the shape the caller sent, the feature gate, what the backend declared, and whether an interceptor is configured. No combination silently narrows or widens the search — every path either reaches storage in a shape that backend evaluates, or is refused.

**What the contract covers is the predicate, not the data.** A backend refuses a predicate it cannot evaluate; it does not refuse one it can evaluate against data that was written before the storage indexed what the predicate needs. An ordering predicate on an attribute over an Elasticsearch index created before the numeric sub-field was configured finds nothing in that index, in the same way a filter on span links finds nothing in spans stored before links were kept. That is a data gap that closes as retention turns the older indices over, and it is distinct from the approximation this section forbids, which would answer the predicate with a wider or a differently ordered set. A backend therefore refuses where the mapping it needs is not configured at all, and evaluates where it is, whatever each index in the time range happens to carry (RFC 0015 §6).

The gate governs one thing: whether a **caller** may put a filter into Jaeger over api_v3. It is consulted only when the request carries one, so the searches a deployment makes while the gate is off pass it untouched, and it never stands between a query and an interceptor.

```mermaid
flowchart TB
    req["api_v3 request"] --> decode["decode the filter field into the AST"]
    decode --> hasFilter{"did the caller<br/>send a filter?"}

    hasFilter -->|yes| gate{"structuredFilters<br/>gate enabled?"}
    gate -->|no| refuseGate(["400 — this deployment takes<br/>no filter from a caller"])
    gate -->|yes| checks{"free of legacy predicate<br/>fields, and well formed?"}
    checks -->|no| refuseBad(["400 — invalid request"])

    hasFilter -->|no| ic{"is an interceptor<br/>configured?"}
    checks -->|yes| ic

    ic -->|yes| toFilter["express every predicate<br/>as one filter"]
    toFilter --> onQuery["OnTraceQuery: narrow, or refuse"]
    onQuery --> icOK{"returned a well-formed<br/>filter?"}
    icOK -->|no| refuseIc(["interceptor error"])

    ic -->|no| declares{"does the backend declare<br/>filter support?"}
    icOK -->|yes| declares

    declares -->|yes| supported{"is every level and<br/>operator declared?"}
    supported -->|no| refuseCap(["501 — unsupported"])
    supported -->|yes| sendFilter["send the filter"]

    declares -->|no| lower{"expressible in the<br/>legacy fields?"}
    lower -->|no| refuseLower(["501 — unsupported"])
    lower -->|yes| sendLegacy["send the legacy fields"]

    sendFilter --> svcName["check the service name"]
    sendLegacy --> svcName
    svcName --> storage[["storage reader"]]
```

Two properties of that order are worth naming, because an earlier arrangement had neither. The interceptor runs **before** the shape is chosen, so it is shown the filter the caller actually sent rather than one rebuilt from a lossy rewrite — a rewrite into the legacy fields drops the level from an attribute predicate, and rebuilding gives back an unqualified one. And because the capability decision comes after, it applies to whatever the interceptor left behind, so an interceptor cannot ask a backend for something it never declared.

The service-name check comes last for a reason of its own: a filter may name the service itself, and the rewrite is what moves that into `ServiceName`, so a backend that cannot search every service is satisfied by a filter that names one (§7, RFC 0013).

Read as end-to-end paths:

| Arrives as | Gate | Backend declares | Interceptor | Storage receives |
| --- | --- | --- | --- | --- |
| legacy fields | either | anything | no | the legacy fields, untouched |
| legacy fields | either | anything | yes | the legacy fields, carrying whatever the interceptor added |
| `filter` | off | anything | either | nothing — the request is refused, and an interceptor never sees it |
| `filter` | on | no filter support | either | the legacy fields, or a refusal if the filter cannot be expressed in them |
| `filter` | on | filter support | no | the filter, once every level and operator it names was declared |
| `filter` | on | filter support | yes | the filter the interceptor left behind, checked against the same declaration |

The third row is worth reading twice: refusing a request is not the same as bypassing an interceptor. A caller's filter with the gate off is refused outright, so there is no query for an interceptor to gate — while that same deployment's ordinary searches, which carry no filter, go through the interceptor exactly as they always did.

**Four stages, and which boundary runs each.** A filter arrives over one of two wires — an api_v3 request, or a remote-storage call such as `FindTraceIDs` or `FindTraceSummaries` — and what happens to it is deliberately four separate steps rather than one:

1. **Decode.** The conversion from the wire message to the AST refuses only what the AST cannot hold at all: an argument with no term set, a call argument carrying no call, a constant that is not the type it declares — `{value: "banana", type: "int"}` names no integer, so there is no node to build for it. Those decode to nothing rather than to a tree. That last refusal is the same kind as the others, not an early semantic check: whether a *representable* tree means anything is settled by the stages below, and decoding says nothing about it. So a caller can decode a payload in order to inspect it, and a test can build a tree the validator rejects.
2. **Validate the structure.** Every operator is one this build defines, with the number and kind of arguments it takes; every level, value type and built-in field name is a defined one; the quantifier's binding rules hold (§5.5). Each ingress runs this before dispatching: the query service on behalf of every API layer above it, and the remote-storage server on what a third party sent it.
3. **Resolve the constants.** An unhinted constant compared against a built-in field is rewritten as that field's declared type, and one that will not parse is refused (§5.2, §5.4). A constant that arrives already typed is checked against the field rather than trusted, and so is a list that declares its element type: a caller who says `int` where the field holds a duration has asked something the field cannot answer. This is what stops the same query being rejected on a backend that receives the legacy predicate fields and accepted by one that evaluates the filter natively. It rewrites nodes rather than annotating them, so nothing here can go stale when an interceptor edits a predicate afterwards — an interceptor's own constants are resolved on the same terms.
4. **Check the capabilities.** Whether *this* backend can serve a well-formed filter — the levels and operators it declared (ADR-013) — which is the only stage that depends on which backend the query is going to.

**What each stage leaves behind.** Decoding leaves a tree the Go AST can hold, and nothing more. Validation leaves one whose every operator, level, value type and field name is defined and whose quantifiers bind, which is what resolution then assumes. Resolution leaves one where every constant compared against a built-in field is the typed node for what that field holds, so no backend parses text itself. The capability check leaves the query untouched: it decides only whether this backend is shown it. Encoding writes what the wire can carry, so a duration or an instant goes back as text — and beside an attribute, where no field declared a type, it comes back untyped — which costs nothing, because an attribute never had a declared type to lose.

**Stages 2 and 3 are one operation.** They always run together and in that order, so they are exposed as a single `FinalizeFilter` in [`internal/storage/v2/api/tracestore`](../../internal/storage/v2/api/tracestore) that validates, resolves and turns each comparison the right way round, and running it again on its own result changes nothing. Every boundary that hands a filter on runs it: the query service on what a caller sent, *again* on what a query interceptor returned, and the remote-storage server on whatever a client sent it. A boundary that ran validation alone would pass on text nobody had read, which is how an interceptor's `span.duration > "2s"` used to reach a backend as an unread string.

Keeping decode separate from validation is why each ingress has to run stage 2 explicitly, and a wire that forgets to is a wire that hands a backend a tree it cannot evaluate. The remote peer repeats stages 1–3 after its own decode: it is a separate process, and what reached it is what a client chose to send.

Encoding is total for a validated tree. It writes whatever the AST holds, because a filter reaches it only after the stages above.

This is clean for the **internal `TraceReader`** API, which is versioned with the binary and can simply drop the redundant scalar fields once the query service populates `filter`. It is harder at the **Remote Storage gRPC API**: those scalar fields are part of the published `storage.v2` contract and existing third-party plugins read them.

A plain additive `filter` field on the existing `FindTraces`/`FindTraceIDs` RPCs would be a *silent* gap at the remote boundary: a plugin that predates `filter` ignores the unknown field and answers from the scalar fields alone, under-filtering with no signal. What closes the gap is a **separate capability declaration that gates the field** — the mechanism in [ADR-013](../adr/013-storage-capability-declaration.md). A backend declares what it can search through `SearchCapabilities` on `tracestore.Reader`, carried across the remote boundary by the `jaeger.storage.v2.Capabilities` service ([jaeger-idl#211](https://github.com/jaegertracing/jaeger-idl/pull/211), merged). RFC 0005's filter capabilities — which levels, which operators, whether boolean `or`/`not` is honored — are declared there as sibling fields alongside the `WithoutServiceName` field ADR-013 shipped first.

So the query service asks before it dispatches: it sends the rich `filter` only to a backend that declares support, and **down-converts** to the legacy scalar fields + `attributes` (rejecting what those cannot express, e.g. `or`/`not`) for one that does not. A plugin predating the declaration reads as least capable (its `Capabilities` service is absent; ADR-013), so the query service never sends it `filter` and the under-filtering case cannot arise. No bespoke filter-aware RPC is needed. The internal `TraceReader` cleanup — dropping the redundant scalar fields once the query service populates `filter` — can proceed independently. (Heavier fallbacks — mirroring the scalars alongside `filter`, or a whole-protocol major bump — apply only if the capability-declaration route is rejected.)

**The vocabulary is closed, and additions are versioned.** An unknown level, operator or value type is refused at every boundary that sees one — the OpenAPI schema, the decode-and-validate path, and the domain validator — and a new one arrives by changing the IDL, not by a backend announcing it. An earlier draft of this section said the opposite, that the value sets are open and an operator this build does not recognize is passed through to a backend that declared it. That cannot work, and the implementation never did it: validation runs before capabilities are consulted, so an operator the validator does not know is refused before anything asks which backend the query is for. Declaring an operator by name in a capability list also cannot teach an older validator its arity, its operand kinds or its result type, which is what would be needed to check, authorize and lower it safely.

**Capability-based degradation.** The backend-wide limits are *declared* through `SearchCapabilities` (ADR-013): which levels a backend searches, which operators it evaluates, and whether it honors boolean nesting. That is coarser than the field vocabulary — declaring the `span` level says nothing about `span.duration` in particular — so what the query service runs before it dispatches is an admission check at the granularity of levels and operators, widened only by the individual built-in fields a backend declares when it stores one field of a level without the level's attributes, and a reader may still refuse a built-in field it cannot serve. Per-field declaration lives in the in-process `FilterCapabilities`, not in the storage protocol, so the wire vocabulary still changes only with the IDL. Naming every field in the capability message is rejected because it would turn each addition to §5.2's vocabulary into a storage-protocol change. What the reader owes in exchange is that refusal: it answers a filter it cannot fully evaluate with an error rather than with the results of the part it could, so a backend never silently returns wrong results. The refusal is one error kind across backends rather than each one's own, so a caller can tell an unsupported filter from a search that legitimately matched nothing. (Surfacing these limits to the UI builder, so it can gray out unsupported options, needs the capabilities exposed on the *public* API — a future addition, since ADR-013's mechanism sits at the storage boundary; §9.)

- **Levels** — ClickHouse declares all five; ES/OS declare span/resource/event, and the scope level by its two served fields rather than as a whole: the write path folds the instrumentation scope's name and version into the span's own tags, so scope.name and scope.version are declared field-by-field while the scope's attributes stay refused (the link level awaits schema evolution). The flat backends declare nothing, and the empty declaration is itself the statement of what they can serve: the query service rewrites the filter into the legacy fields for any backend that declares no filter support, and that rewrite reaches exactly the levels the flat index holds (span/resource/event, §1.6) because the legacy `attributes` map searches all three at once. A predicate naming any other level has no legacy form and is refused, not widened.
- **Operators** — the implemented operator set is declared; a backend that has not implemented `regex`/`gt`/… does not advertise it, and the query service refuses such a predicate rather than letting the backend approximate.
- **Boolean structure** — declared through the same operator list rather than an axis of its own: ClickHouse and ES/OS list `and`, `or` and `not`. The flat backends list nothing, and the legacy rewrite carries only a conjunction of equalities and the two inclusive bounds on `span.duration`, so an `or`/`not` call is refused up front while their conjunctive subset still runs. A flat backend therefore has no `FilterCapabilities` of its own to declare: a declaration would restate what the rewrite already enforces in one place for every such backend, and would oblige the reader to run the same rewrite a second time ([#9707](https://github.com/jaegertracing/jaeger/pull/9707) was closed for that reason).
- **Remote-storage plugins** — a plugin that declares no filter capability (or predates the `Capabilities` service, and so reads as least capable) receives only the legacy `attributes` and behaves exactly as today; the query service populates `attributes` from a purely-conjunctive, unqualified `filter` for it.

**Declaring filter capabilities.** These limits are declared through ADR-013's `SearchCapabilities`, extended with a `filter` sub-message alongside the existing `without_service_name` flag. Grouping the filter limits in one message keeps the zero value the least capable answer — an absent or empty `filter` means the backend serves only the legacy predicate fields:

```protobuf
message SearchCapabilities {
  bool without_service_name  = 1;   // ADR-013
  bool same_span_conjunction = 2;   // reported: is a conjunction matched within one span?
  FilterCapabilities filter  = 3;   // RFC 0005; absent or empty = legacy predicate fields only
}

message FilterCapabilities {
  repeated string levels    = 1;    // span|resource|scope|event|link; empty = unqualified only
  repeated string operators = 2;    // and|or|not|eq|ne|gt|lt|gte|lte|regex|exists|in|not_in|phrase|fulltext|some
}
```

`levels` and `operators` are **refusal gates**: the query service rejects a predicate that names a level or an operator the backend did not list, mapping to `Unimplemented` / HTTP 501 because the same predicate is valid on a backend that lists them, where a predicate malformed on its own terms is `InvalidArgument` / HTTP 400 ([ADR-013](../adr/013-storage-capability-declaration.md#enforcement)). The boolean combinators are declared as operators like any other rather than through a flag of their own, so a backend confined to the conjunctive subset is one that lists `and` and omits `or` and `not`; nesting is not declared at all, because `and` is associative and a caller flattens a nested conjunction before asking. An absent `filter` message and an empty one mean the same thing — no support — so a backend opts in only by naming what it serves and there is no half-declared state to read differently. `same_span_conjunction` is **reported, not enforced**: a backend whose flat index intersects at trace granularity declares `false`, and the query service surfaces that looser scoping to the caller rather than refusing the conjunction — refusing every multi-predicate query on the flat backends would regress their long-standing tag search. ClickHouse and ES/OS declare the full sets they implement and `same_span_conjunction=true`; the flat backends declare no `filter` at all and report `same_span_conjunction=false`, since the legacy rewrite is what carries their conjunctive subset and already refuses everything outside it (see the degradation bullets below). `same_span_conjunction` sits on `SearchCapabilities` rather than inside `filter` because it also characterizes the legacy `attributes` conjunction, which shares the evaluation path. A caller reads it, with the filter capabilities beside it, from the api_v3 `Capabilities` service (`GET /api/v3/capabilities`, [ADR-013 §Reporting](../adr/013-storage-capability-declaration.md#reporting)), so "reported" means reported to the caller and not only to the query service.

**The gate and the query interceptor are separate opt-ins.** A [query interceptor](../../components/extension/jaegerquery/queryinterceptor/interceptor.go) is shown every predicate as a filter whatever shape the caller sent, so an interceptor deployment expresses legacy fields as a filter on every search — including while `jaeger.query.structuredFilters` is off. This is not a hole in the gate. The gate governs whether a *caller* may put a filter into Jaeger over api_v3, which is the unstable public API it exists to withhold, and it is consulted only for a filter the caller sent; the filter an interceptor works in is built by the query service and never leaves the process. So the two compose without either consulting the other: with neither enabled a deployment runs exactly as it did before this RFC, and with an interceptor alone the query service builds a filter, shows it, and converts back to whatever the backend evaluates, while no filter crosses a public boundary. What an interceptor asks for is checked against the backend's declaration on the same terms as a caller's filter, because the interceptor runs before that check rather than after it.

Requiring the gate in order to run an interceptor was considered and rejected. It would make anyone who wants access control at query time also open the api_v3 `filter` field to every client — strictly more exposure than they asked for, and the opposite of what the gate is for. It would also break the interceptor deployments that predate the filter. The interceptor extension is experimental in its own right, and an implementation that reads `Query.Filter` has already opted into the AST by compiling against it, so a second switch would gate something its user cannot avoid.

**Shipping it behind a gate.** A feature gate admits the field: `jaeger.query.structuredFilters`, registered Beta and so enabled unless a deployment turns it off, which means a deployment that disables it behaves exactly as it did before the field existed. It shipped Alpha in v2.21.0 and was promoted once the Elasticsearch and OpenSearch readers evaluated the filter natively against a running cluster; the remaining milestones extend what backends serve rather than change the AST a caller sends. The query service consults the gate alongside its other refusals, before it asks the reader for its capabilities, so while the gate is off none of what a caller's filter would drive runs — the capability check, the down-conversion, the remote-storage encoding, or a backend's own lowering. The API layers do not consult it, because refusing a query the deployment cannot serve is the query service's job for every other such refusal too. A request that carries a filter is refused rather than served with the filter ignored, because dropping a predicate would answer with every trace in the time range. The gate admits filters into the query path; whether a backend evaluates one is a switch that backend registers for itself, `jaeger.<backend>.structuredFilters`, because the API and each backend's implementation earn confidence on different schedules.

**The query-interceptor contract speaks filters.** jaeger-query lets an extension gate a search before it runs ([`queryinterceptor`](../../components/extension/jaegerquery/queryinterceptor)), and scoping a search means reading and narrowing its predicates. So an interceptor is shown the query in filter shape whatever shape it arrived in: a legacy request is converted for it, and what reaches storage afterwards is converted back to the shape that backend expects. Every predicate therefore reaches an interceptor in one place, instead of a filter beside four fields that can say the same thing twice, and an interceptor that narrows a legacy-shaped query with something those fields cannot carry is refused on the way out with the error the query service would have raised for that filter. One consequence is worth stating plainly: this conversion runs for every search in a deployment that configures an interceptor, including while the feature gate above is off, because filter shape is what the contract is defined in terms of.

**Prefix syntax as the human on-ramp.** The verbose structured form is machine-first. For humans (the UI text box, `curl`), the query parser accepts a prefix shorthand that normalizes into the structured expression — `resource.deployment.environment:staging` → an `eq` call over `attr{key:"deployment.environment",level:"resource"}` and `scalar{"staging"}`; `duration>2s` → a `gt` call over `field{name:"duration",level:"span"}` and `scalar{"2s"}`. This is a convenience layer over the same AST, not a second contract, and it means the UI need never emit the verbose operand JSON by hand. A `level.`-prefixed key always lowers to an *attribute* of that level; a bare unprefixed built-in name (`duration`) reaches the span built-in, but the shorthand has no form for a built-in field at an explicit non-span level (`resource.service`, `event.name`), which the structured form expresses directly — the shorthand vocabulary is an open question (Q3).

---

## 8. Considered alternatives

The structured model of §4–§6 is option C. Three lettered alternatives (A, B, D) were considered and not adopted, along with a free-text surface (the A–D labels are retained from the design's earlier drafts, which enumerated the options):

- **A — change the default level of the existing `attributes` field** (a `search_all_attribute_scopes` boolean). *Rejected.* It silently changes the semantics of an existing field (a migration flag-day), offers only binary "span+resource vs all" precision, and extends to neither operators nor boolean composition. A dead end.
- **B — encode the level as a key prefix** (`resource.k8s.namespace.name`). *Not a competing data model — adopted as text sugar* (§7). As an API contract it is rejected: the convention is implicit and unvalidated, collides with user keys that happen to start with a level name, and cannot express operators or booleans.
- **D — backend metadata level-skipping** (ClickHouse consults its `attribute_metadata` view to skip levels a key was never seen at). *Orthogonal, and already implemented.* A ClickHouse-local optimization needing no API change; the typed `filter` makes its lookup avoidable when a type is supplied (§5.4) but neither depends on nor replaces it.
- **A free-text query language** (parse a TraceQL/BTQL/SQL string). *Non-goal* (§2). Jaeger commits to a structured AST; a text surface, if ever desired, can compile to this same AST without changing the contract.

**AST node-shape decisions.** Four shape choices within the structured model, each with the alternative it was chosen over:

- **Separate `attr` / `field` / `nested` reference terms, not one `Reference{name, level, attr}`.** This RFC first proposed the single node: a built-in field and an attribute are both "a value read off the span/trace," so one node parameterized by level, with an `attr` flag picking between them. That reasoning still holds for what the two *are*; what it missed is which states the encoding admits. The flag means nothing without a level, because an unqualified reference is always an attribute, so `{name: "x"}` and `{name: "x", attr: true}` spell one thing two ways. "The whole collection" became an empty `name` that is significant in one operator position and meaningless everywhere else — and a collection reference could carry `attr: true`, which validation had no reason to inspect. Those are states a validator must reject rather than states the type system prevents, and every visitor, converter and interceptor has to know which bits matter where. The original objection — that a bare field-name string cannot carry a level — is answered by giving each term its own level field rather than by merging the terms. Three arms give exhaustive cases and let `some` declare that its first operand *is* a nested collection (§5.1, §6.1).
- **`in`/`not_in` take a `List` operand, not variadic scalar args.** The set is a first-class `List` literal (one type for every element, §5.4), so `in`/`not_in` stay binary `[subject, set]` like every other operator. *Rejected:* `Call(op="in", args=[subject, s1, s2, …])` — a variadic form invents a "first arg is the subject, the rest are the set" convention unique to `in`, lets a `ref`/`call` slip into set positions, and carries a `type` per element (admitting a heterogeneous set validation must then reject). The concern that a first-class `List` enables nonsensical ASTs is closed by `filter: Call` (a list cannot be the top-level filter) and by validation catching a list in a scalar position, the same class as any other type error.
- **Top-level `filter` is a `Call`, not an `Expression` (nor an implicit-AND list).** A filter always applies a boolean operator, so the field is a `Call`; the top level then carries no `Expression` oneof envelope — `{"op":…}` on the wire, not `{"call":{…}}` — so the common single-predicate query is shorter, and a single node gives one canonical encoding of conjunction (an `and` call) rather than a second, implicit one (a top-level list). *Rejected:* `Expression filter` — the composability it appeared to buy (a filter being the same type as any sub-expression) is a host-language concern, met by a one-line `Expr(call)` wrap in a typed builder, not something the wire must carry, so the constant envelope on every request buys nothing. A top-level implicit-AND list was also rejected: it is a second way to spell AND, and forces a one-element list for a top-level `or`.
- **Scalars carry a string `value` + optional `type` hint, not a typed `oneof`** (§5.4). A typed `oneof {int64|double|bool|string}` cannot express the *match any type* default the data model needs (§5.4), and unit-bearing values (`duration` = `"2s"`, future timestamps) have no native proto scalar and revert to strings regardless. The stringify "tax" for a known-typed caller is paid once by the builder (§6.3); wire packing is immaterial at query-payload sizes. *Rejected:* a typed `oneof` — its strictness is illusory here, since it cannot represent "any type."

**ClickHouse text search that requires a text index.** The M3 lowering works without a text index; the alternative that requires one is recorded here.

- **The lowering answers both operators with or without a text index, and `phrase` lowers to `hasSubstr` over `tokens`, not to `hasPhrase`.** The alternative makes a text index a requirement and lowers `phrase` to `hasPhrase` and `fulltext` to `hasAllTokens`, so that ClickHouse reads only the values that the index selects, and not every value of the rows that pass the other conditions. *Not adopted for M3:* the oldest supported ClickHouse version has no `hasPhrase`, a newer one has a `hasPhrase` that takes one string and not the array of words that M3 binds, and no index that was tested answers a condition on a group of the `nested` layout or on an event attribute, while link attributes were not tested (§5.3 names the versions and the tests). A text index stays the intended way to answer text search. `fulltext` already lowers to `hasAllTokens`, and an index on the expression that the condition reads answers it, so defining the index is follow-up work and changes no lowering of `fulltext`. For `phrase` on a hoisted column, two conditions use that same index: the `phrase` condition joined by `AND` with the `fulltext` condition over the same words, on both tested versions, and `hasPhrase`, on the version that has it. The reader emits the first condition for a caller who writes both operators, and for a `phrase` on a hoisted column that has a text index (§5.3). It does not emit the second. The follow-up work is that `phrase` lowers to `hasPhrase`. `hasPhrase` matches other values than M3 only for a listed word that holds a character at which the tokenizer splits, which validation refuses, so that lowering changes the result of no filter that the API accepts (§5.3).

---

Three things this RFC is asked for and does not adopt, recorded so the question does not have to be re-litigated:

- **A single `Scalar` carrying a derived semantic type, an operator signature table, and inferred result types on every `Call`.** The goal is right and §5.3 and §5.4 adopt most of it: what each operator means, and constants as typed nodes resolved against the field registry. *Rejected as posed*, on two counts. Hanging a derived type beside a wire hint on one `Scalar` invites both hazards §5.4 describes — an annotation that goes stale when an interceptor rewrites its predicate, and struct equality quietly changing meaning for every consumer that compares filters. Typed nodes carry the same information with nothing to invalidate. And an inferred result type on `Call` only matters once a call may appear as a comparison operand, which no operator in this RFC allows; adding it now would be a field nothing reads. Two related ideas are left out for the same reason: a `Dynamic` literal type, which describes a *reference's* runtime value rather than a constant and so belongs to storage's resolution, not to the AST; and distinct node types for IDs, status and span kind, which are text this API checks until a consumer wants the parsed form (§5.4).

- **An opaque extension node for backend-specific operations.** No backend has asked for one, and an extension form needs an argument contract, a result type and a round-trip story before it is safe to parse, authorize or lower. Closing the vocabulary (§7) is the honest position until something concrete needs it.
- **A canonical form and a normalizer** — flattening associative calls, sorting commutative operands, sorting and deduplicating membership lists. The uses put forward for it are caching, comparing filters in an interceptor, and stable logging; nothing caches a filter, and an interceptor replaces the filter rather than comparing it. Sorting also destroys information a backend may want: operand order can drive index selection, and it is what a diagnostic shows back to the user. The flattening that is actually needed already happens where it is needed — the legacy-shape rewrite flattens conjunctions, and the fluent builder flattens as it composes. Revisit when something genuinely compares or caches filters.

## 9. Implementation roadmap

PR-sized milestones with explicit exit bars, grouped into stages. The API is L2 from the start; capable backends (ClickHouse, ES/OS) evaluate the full tree, while the flat backends support only its conjunctive subset. The cross-backend API contract is where the coordination cost lives.

**How a new operator lands.** An operator added after the initial set goes through four steps in this order. The text-search pair of §5.3 is the first to do so.

1. **Design, in this RFC.** The operator's meaning is written here before any code: what it asks of the span in backend-neutral terms, the shape of its operands, and which behaviors every backend must share and which a backend may add. The text-search operators needed two decisions here. "Full-text search" means different things to different people (any word, an exact phrase, all words in any order), so the meaning had to be chosen before it could be implemented; and a string operand is a small query language while a list is not, so the operand shape had to be chosen too.
2. **Vocabulary, in jaeger-idl.** A jaeger-idl release adds the operator to the `op` vocabulary (§6.1–§6.2) and to the operator list in the `FilterCapabilities` comment, which §7 mirrors. Concretely that is the constant, the vocabulary entry and its documented semantics in the `query/expression/v1` package, whose tests check the vocabulary against the published OpenAPI schema. The IDL is a separate repository because it defines the API's meaning for every implementation: the public API, the storage API and remote-storage plugins. A constant parked in this repository to skip that step leaves the contract where only one implementation can read it. It also leaves the generated clients and the schema tests rejecting a filter the operator permits.
3. **Reference evaluation and the filter e2e suite, in this repository.** One PR does the following.
   - It evaluates the operator in the memory store and removes the operator from the store's exclusion list in [`memory.go`](../../internal/storage/v2/memory/memory.go). Validation in `internal/storage/v2/api/tracestore` and a builder method in [`internal/expression`](../../internal/expression/predicate.go) land earlier, with the jaeger-idl bump: the validator's exhaustiveness test and the builder's fail on a vocabulary entry neither covers, and the memory store declares every operator in `expression.Operators()` except those on its exclusion list, so a release can be adopted before the store evaluates the operator. The memory store goes first because it has no schema to migrate and no analyzer to choose, so its implementation is exactly the required rows and nothing more. A case that passes there and fails on a real backend is a defect in that backend's lowering, not a disagreement about what the operator means.
   - It adds the fixtures and cases that pin the contract to the shared filter e2e suite ([`filters.go`](../../internal/storage/integration/filters.go)). A case needs no opt-out in [`capabilities`](../../internal/storage/integration/capabilities/capabilities.go) for the operator: the battery reads each reader's `FilterCapabilities` and expects the traces the corpus holds for a declared operator and a refusal for an undeclared one, so every other backend proves that it refuses rather than approximates until the PR that implements the operator changes its declaration.
4. **One PR per backend.** Each implements the operator and removes that backend's excuse, so the e2e run that proves the lowering, the schema and the contract agree already exists when the backend code lands. A backend PR without its conformance cases has only snapshot tests, which check the query a filter lowers to and not the traces that query returns.

**Stage A — API foundation (additive, no behavior change)**

- ✅ **M1 — Proto types in jaeger-idl.** Add `Expression` with its `attr`/`field`/`nested` reference terms, `Scalar`, `List`, and `Call` (with `level`/`op`/`type` as string enumerations whose closed sets are declared in the OpenAPI schema — §6.2) and the `filter` field on `TraceQueryParameters`, in both the public api_v3 and the storage/v2 protos; and the `filter`/`same_span_conjunction` capability fields on `storage.v2.SearchCapabilities` (§7). Legacy `attributes` untouched. *Initial delivery may ship the reference and `scalar` terms with span-level attributes and built-in fields, and phase in the `list` term, the non-span levels, and the `some` quantifier (§5.5), since the oneof and the `op` vocabulary are additive.* **Delivered in [jaeger-idl#206](https://github.com/jaegertracing/jaeger-idl/pull/206), which encodes the recursive `Expression` + `Call` AST (the `attr`/`field`/`nested`/`scalar`/`list`/`call` terms and the `level`/`op`/`type` string enumerations) per §6.1–§6.2, and the `FilterCapabilities` fields per §7, and in [jaeger-idl#212](https://github.com/jaegertracing/jaeger-idl/pull/212), which bounds how deeply a filter nests and checks each vocabulary against the published OpenAPI schema. Released as [v0.11.1](https://github.com/jaegertracing/jaeger-idl/releases/tag/v0.11.1).** *Exit:* generated types compile and vendor cleanly; existing api_v3 callers byte-for-byte unaffected.
- ✅ **M2 — Plumb the filter through the query service to the storage interface** — delivered as a stack: [#9349](https://github.com/jaegertracing/jaeger/pull/9349) generated code, [#9354](https://github.com/jaegertracing/jaeger/pull/9354) the filter builder, [#9355](https://github.com/jaegertracing/jaeger/pull/9355) the wire conversion, [#9356](https://github.com/jaegertracing/jaeger/pull/9356) the storage declaration, [#9357](https://github.com/jaegertracing/jaeger/pull/9357) the query service, [#9358](https://github.com/jaegertracing/jaeger/pull/9358) remote storage, [#9359](https://github.com/jaegertracing/jaeger/pull/9359) the api_v3 edge, and [#9360](https://github.com/jaegertracing/jaeger/pull/9360) the query interceptor. Extend the internal `TraceQueryParams` ([`reader.go`](../../internal/storage/v2/api/tracestore/reader.go)) to carry the expression tree alongside the legacy `Attributes` map, and translate the proto field in the api_v3 handler. With no backend routing yet, a purely-conjunctive tree over indexed levels is treated as unqualified search-all (today's results); non-conjunctive trees, unsupported operators, and predicates naming a level the backend cannot honor (link, instrumentation on the flat backends; §1.6) are refused at the edge — up front where the query service can read the backend's declared filter capabilities (`SearchCapabilities`, [ADR-013](../adr/013-storage-capability-declaration.md)), at query time otherwise. *Exit:* a conjunctive filter over indexed levels reaches every backend as unqualified attributes and returns today's results; `OR`/`NOT`, unsupported operators, and unsupported levels are refused; plugins ignoring `filter` are unaffected. **As delivered it also carries** the feature gate and the interceptor contract described in §7, and the filter AST as Go types in jaeger-idl (`query/expression/v1`) — hand-written and independent of the generated protos, so that the public query API, the internal storage API and the interceptor contract all name one AST rather than converting between three spellings of it.

**Stage B — Backend routing (one PR per backend, parallelizable after M2)**

- ✅ **M3 — ClickHouse.** Route level-qualified predicates to their typed Map column ([`query_builder.go`](../../internal/storage/v2/clickhouse/tracestore/query_builder.go)) and lower the boolean tree into the SQL `WHERE` (`AND`/`OR`/`NOT`); an empty level keeps the span-or-resource expansion. *Exit:* level-qualified/boolean queries emit the corresponding SQL; unqualified queries byte-identical to today. The filter battery in the shared storage integration suite runs against ClickHouse for the cases the declared operators and the five levels cover. The work is tracked in [#9675](https://github.com/jaegertracing/jaeger/issues/9675). **Delivered in:**
  - ✅ [#9701](https://github.com/jaegertracing/jaeger/pull/9701) lowers the filter in [`filter.go`](../../internal/storage/v2/clickhouse/tracestore/filter.go) and declares `FilterCapabilities()`: all five levels (the only persistent backend that does, since ClickHouse's typed Map columns index scope and link the same as the other three), `and`, `or`, `not`, `eq`, and `gt`, `lt`, `gte` and `lte`, which that PR evaluates on `span.duration` only.
  - ✅ [#10195](https://github.com/jaegertracing/jaeger/pull/10195) adds `ne`, `exists`, `in` and `not_in` on attributes at all five levels and on the mapped built-in fields. `exists`, `ne` and `not_in` test the presence of an attribute in the typed columns of the types that the attribute metadata reports for the key. The metadata views record every key on insert, so no span inserted after the views were created stores a key that the metadata does not know. `exists`, `ne` and `not_in` on such a key therefore match nothing. `eq` and `in` compare an untyped constant with the string columns when the metadata reports no type that reads it. A key, type and level found only in spans inserted before the views were created is absent from the metadata. `eq` and `in` with an untyped constant find such a span only when no type that the metadata reports at the requested levels reads the constant and the span stores the attribute as a string. In every other case the span is not found.
  - ✅ [#10196](https://github.com/jaegertracing/jaeger/pull/10196) maps every built-in field except `resource.schemaURL` and `scope.schemaURL`, which the spans table does not store, and evaluates the ordered comparisons on each mapped field except `span.kind` and `span.status`. No comparison matches an absent value; only a boolean `not` does.
  - ✅ [#10198](https://github.com/jaegertracing/jaeger/pull/10198) adds `regex` on string attributes and on the built-in fields that hold text. ClickHouse turns on the RE2 `s` flag, which lets a dot match a newline; the lowering turns it off for a pattern whose dot must not match one.
  - ✅ [#10199](https://github.com/jaegertracing/jaeger/pull/10199) adds the ordered comparisons on attributes: a typed constant is compared only with the values stored in its own type, and an untyped constant is compared with the values of the string, int and double types that the attribute metadata reports for the key.
  - ✅ [#10200](https://github.com/jaegertracing/jaeger/pull/10200) adds `some` over the events or the links of a span, lowered to one `arrayExists` lambda inside which a reference at the quantified level reads the quantified element; a `some` nested in another `some` is refused, over the other level too, because both lambdas bind the same name.
  - ✅ [#10203](https://github.com/jaegertracing/jaeger/pull/10203) adds `phrase` and `fulltext` on the string attributes of every level, as §5.3 describes.
- ✅ **M4 — Elasticsearch/OpenSearch.** Route span/resource/event levels to their fields and lower the boolean tree into a `bool` query; the scope and link levels are rejected pending schema evolution. **Delivered in [#9350](https://github.com/jaegertracing/jaeger/pull/9350), which lowers the filter in [`core/filter.go`](../../internal/storage/v2/elasticsearch/tracestore/core/filter.go) and `buildFilterQuery` ([`core/reader.go`](../../internal/storage/v2/elasticsearch/tracestore/core/reader.go)), and declares what the reader can serve through `FilterCapabilities()`: the span, resource and event levels, `and`/`or`/`not`, and `eq`, `ne`, `gt`, `lt`, `gte`, `lte`, `regex`, `exists`, `in` and `not_in`. The scope and link levels, which this schema does not index distinctly, and the `some` quantifier, whose correlated matching over a span's events is not implemented, are refused rather than approximated. Ordering reaches `span.duration` numerically and the built-in text fields `span.name` and `event.name` lexicographically. [RFC 0015](./0015-typed-attribute-indexing-elasticsearch.md) added numeric attribute ordering in [#9321](https://github.com/jaegertracing/jaeger/pull/9321), behind an alpha feature gate; with the gate off, ordered attribute comparisons remain refused rather than answered lexicographically. The declaration stays coarser than the reader — the operator is declared and the level is declared, and only a field/operator pairing can be unservable, so this refusal comes from the reader at query time rather than from the capability check.** *Exit:* level-qualified and boolean queries lower to the corresponding `bool` query; the pre-existing unqualified snapshots are unchanged. **What the reader declares is now checked against a running cluster** by the filter e2e suite, which the code calls the filter battery, in the shared storage integration tests ([`filters.go`](../../internal/storage/integration/filters.go), [#9381](https://github.com/jaegertracing/jaeger/pull/9381)): every declared level, built-in field and operator searches a four-trace corpus and is held to an exact result set, and the shapes the reader refuses — an unindexed level, an unevaluated operator, an unindexed built-in field, and ordering an attribute indexed as text — are asserted to come back as refusals rather than as a wider answer. It runs against Elasticsearch and OpenSearch in both tag-storage modes, and both through a Reader directly and through the api_v3 edge of a running jaeger binary.
- ✅ **M5 — Cassandra + Badger (legacy rewrite).** The flat backends stay on the legacy rewrite and declare no `FilterCapabilities`. The query service lowers a filter into the legacy fields for every backend that declares none (§7), and that one code path already yields what this milestone asked each backend to declare: equalities over the span, resource and event levels and inclusive bounds on `span.duration`, joined by `and`, with `or`/`not`, every other operator and every unindexed level refused before dispatch. A declaration in each reader would express that decision in a second and third place, and the reader would have to run the same lowering again because the v1 readers beneath it read only the legacy fields, so the per-backend declaration this milestone first proposed was dropped ([#9707](https://github.com/jaegertracing/jaeger/pull/9707)). The shared filter e2e suite does not run against these backends, since on them it would exercise only the rewrite; the rewrite is checked by `RunFilterRewriteTest`, which asks one question through the legacy fields and as the filter that means the same thing and requires the two answers to match; it runs against the memory backend only, because the rewrite does not depend on the backend. *Exit:* met by the rewrite path in `queryToReaderCapabilities`, its unit tests and that memory run; no backend change.

**Stage C — Ergonomics and UI**

- **M6 — Prefix/shorthand parser** (§7) — normalize `resource.k:v`, `duration>2s`, etc. into the AST in the api_v3 HTTP parser ([`query_parser.go`](../../cmd/jaeger/internal/extension/jaegerquery/internal/apiv3/query_parser.go)). *Exit:* shorthand reaches storage as the structured predicate; unprefixed keys unchanged.
- **M7 — UI builder** — a filter builder emitting `filter`, starting with the conjunctive subset (chips with a level/field selector) and adding nested groups later; the legacy text box keeps populating `attributes`. **Type foundation in flight — [jaeger-ui#4371](https://github.com/jaegertracing/jaeger-ui/pull/4371) regenerates the api_v3 zod client with the filter-AST schemas (`Expression`, its three reference terms, `Scalar`, `List` and `Call`) the builder emits against; the generator reproduces the recursive AST and string enumerations with no manual fixups, and regenerating against the released schema is what takes it out of draft.** *Exit:* existing search unaffected; qualified predicates emit `filter`.

**Stage D — Text search (§5.3)**

- ✅ **M8 — `phrase` and `fulltext` in the memory store and the filter e2e suite.** The prerequisite is jaeger-idl v0.13.4, which adds both operators to the `op` vocabulary (§6.1–§6.2) and defines every operator through the `operators` option on `Call.op`; the bump to it validates both operators in `internal/storage/v2/api/tracestore` (an attribute reference and a non-empty list of words, §5.3), gives each a builder method, and places both on the memory store's exclusion list so that the store declares no operator it would refuse. One PR in this repository then evaluates both in the memory store over lowercased words split on Unicode whitespace and takes them off that list. The PR adds a fixture with a long text attribute and cases for a matching phrase, the same words reordered (not matched by `phrase`, matched by `fulltext`), the same words in order but with another word between them (not matched by `phrase`, so the case proves adjacency), a `fulltext` list of which only one word is present (not matched, so the case proves every word is required), a case-folded variant, and the refusal of each operator by a backend that does not declare it. No backend carries an opt-out from these cases, rather than Elasticsearch and OpenSearch keeping one until M9 and M10 as first planned: the filter battery derives each case's expected outcome from the reader's declaration, so a backend that does not declare the operators is held to refusing them. *Exit:* the shared filter e2e suite passes against the memory store; the query service refuses both operators for every backend that has not declared them. Delivered in [#9791](https://github.com/jaegertracing/jaeger/pull/9791), which evaluates both operators in the memory store ([`filter.go`](../../internal/storage/v2/memory/filter.go)) and adds the `text-search` fixture and its cases to the filter battery ([`filters.go`](../../internal/storage/integration/filters.go)).
- **M9 — `phrase` on Elasticsearch/OpenSearch.** Index an analyzed `text` sub-field beside the keyword for the attribute keys a deployment lists, with the analyzer named in the same setting. Refuse at startup a listed key that the resolved `tags_as_fields` settings do not elevate. Lower the operator on the elevated field only, as §5.3 describes, and refuse it on an unlisted attribute with an error naming the setting; the Elasticsearch suite pins both that refusal and the refusal of an event attribute. The suite gains a field beside `numericAttributes` that sets the key list and the analyzer on the factories under test ([`elasticsearch_test.go`](../../internal/storage/integration/elasticsearch_test.go)), and the Elasticsearch suite swaps the `phrase` positive opt-out from M8 for the `phrase` refusal opt-out. [#9650](https://github.com/jaegertracing/jaeger/pull/9650) is in flight toward this milestone and lands after M8. *Exit:* the shared `phrase` cases pass against a running cluster; the template and the reader land in the same PR.
- **M10 — `fulltext` on Elasticsearch/OpenSearch.** Lower the operator over the sub-field M9 adds, as §5.3 describes, with stemming and stop-word cases in the Elasticsearch suite, under a second configuration that names the `english` analyzer, rather than in the shared filter e2e suite, and swap the `fulltext` positive opt-out from M8 for the `fulltext` refusal opt-out. *Exit:* the Elasticsearch suite's `fulltext` cases pass against a running cluster.

**Out of scope (future, this model enables):**
- A `trace` level and its whole-trace built-in fields (`traceDuration`/`rootName`/`rootService`) — no Jaeger backend stores a trace-level entity, so these need the trace assembled and are left to a future enhancement (§5.1–§5.2). Also IDs, and built-in fields beyond the initial span set.
- Levels beyond the OTLP five (e.g. `parent.`, the parent span's attributes) — §5.1.
- ES/OS schema evolution to index scope and link attributes distinctly (§1.6) — unblocks those levels in M4.
- A discovery API returning keys, their type(s), and sample values per level — the piece that feeds typed predicates and autocomplete (§5.4); ClickHouse-first.
- Nested access into JSON-valued attributes via the `json_extract` operator (§5.6) — the AST already accommodates it as a function; its per-backend storage feasibility is being evaluated separately.
- Tiers L3–L5 (§4): result shaping, aggregation/metrics (metrics subsystem), and structural/trace-tree queries.

---

## 10. Open questions

1. **Built-in-field phasing.** Which built-in fields are required in the first implementation (span `duration`/`name`/`status`/`kind`) versus deferred (event/link fields, IDs; whole-trace fields are out of scope, §9)? And which levels' correlated matching (§5.5) ships first?
2. **Shorthand vocabulary (§7).** Two related gaps: an escape for user keys that literally begin with a level name (a `level.`-prefixed key otherwise reads as level-qualified), and a form for a built-in field at an explicit non-span level (`resource.service`, `event.name`), which a `level.`-prefixed key cannot reach because it always lowers to an attribute. Or is the structured JSON form the sufficient alternative for both?

---

## 11. References

**Jaeger code**
- [Internal storage API `TraceQueryParams`](../../internal/storage/v2/api/tracestore/reader.go) — current unqualified `Attributes` field
- [ClickHouse query builder](../../internal/storage/v2/clickhouse/tracestore/query_builder.go) — 5-level OR expansion
- [ClickHouse attribute metadata](../../internal/storage/v2/clickhouse/tracestore/attribute_metadata.go) — type/level metadata view (Option D)
- [Elasticsearch tag query](../../internal/storage/v2/elasticsearch/tracestore/core/reader.go) — multi-field OR expansion
- [api_v3 HTTP query parser](../../cmd/jaeger/internal/extension/jaegerquery/internal/apiv3/query_parser.go) — `query.attributes` parsing
- [jaeger-idl#206](https://github.com/jaegertracing/jaeger-idl/pull/206) — proto foundation (M1)
- [jaeger-idl#212](https://github.com/jaegertracing/jaeger-idl/pull/212) — the nesting bound and the vocabulary checks against the published schema (M1)
- [#9461](https://github.com/jaegertracing/jaeger/pull/9461) and [jaeger-idl#219](https://github.com/jaegertracing/jaeger-idl/pull/219) — the filter validator, in [`internal/storage/v2/api/tracestore`](../../internal/storage/v2/api/tracestore) since it moved out of jaeger-idl (§7)
- [Python SDK prototype](../../sdk/python) — a fluent builder per §6.3 plus a gRPC client that runs its output; [`internal/expression`](../../internal/expression) is the Go builder it mirrors
- [ADR-013](../adr/013-storage-capability-declaration.md) — storage capability declaration (`SearchCapabilities`), the mechanism RFC 0005's filter capabilities plug into (§7)
- [jaeger-idl#211](https://github.com/jaegertracing/jaeger-idl/pull/211) — the `jaeger.storage.v2.Capabilities` service (§7)
- [#9067](https://github.com/jaegertracing/jaeger/pull/9067) — merged `FindTraceSummaries` into the main `tracestore.Reader`, removing the optional `SummaryReader` interface

**External**
- [OpenTelemetry trace data model](https://opentelemetry.io/docs/specs/otel/trace/api/) — the five attribute levels
- [Grafana TraceQL documentation](https://grafana.com/docs/tempo/latest/traceql/) and [TraceQL overview (Giant Swarm)](https://docs.giantswarm.io/overview/observability/data-management/data-exploration/traceql/) — scopes, intrinsics, and structural/metrics tiers
- [Braintrust BTQL](https://www.braintrust.dev/docs/reference/btql) — structured SQL-like query language (prior art)

---

## Appendix A: ClickHouse text index tests

The statements of §5.3 and §8 about which conditions ClickHouse answers from a text index are backed by a scripted test. Its files are in [`0005-structured-query-filters/`](./0005-structured-query-filters/):

| File | Content |
| --- | --- |
| `run.sh` | Runs every test on one ClickHouse image and prints each result under the identifier of its test |
| `text-index.sql` | The tables, the rows and the tests T1 to T8 |
| `statements.sql` | The tests T9 and T10, one per line. `run.sh` runs each line in a process of its own, because a statement that fails ends the process |
| `results-26.3.txt` | Output of the script on `clickhouse/clickhouse-server:26.3.77`, the image that the repository pins in `docker-compose/clickhouse/docker-compose-lts-march.yml` |
| `results-26.8.txt` | Output of the script on `clickhouse/clickhouse-server:26.8.52`, the image that the repository pins in `docker-compose/clickhouse/docker-compose-lts-august.yml` |

The command `./run.sh > results.txt`, run in `docs/rfc/0005-structured-query-filters/`, repeats the run, and `CLICKHOUSE_IMAGE` selects another image. A run needs Docker. Nobody has to repeat it to review this document: each claim in the body names a test, and the table below gives the result that the committed output holds for it.

The tests exercise ClickHouse only. Jaeger was not part of them. The tests create reduced tables, not the `spans` table of Jaeger's template. They write the searched words into the statement as an array literal, where the reader binds them to a `?` placeholder. ClickHouse receives the same text in both cases: `clickhouse-go` v2.51.0, the driver that the reader uses, replaces each `?` with the formatted value in the statement text before it sends the statement (the `bindPositional` function in its `bind.go`), and it formats a list of strings as an array literal.

### A.1 Environment

- Every test runs in `clickhouse local`, which is the ClickHouse engine without a server, inside a container that Docker removes when the command ends. `run.sh` names both images by digest: the first is its default, and its usage comment gives the second. The tests change one setting, `index_granularity = 100` on each table of 10,000 rows, which divides the table into 100 granules.
- Table `t` has 10,000 rows. Three rows of one granule hold both searched words, and every other row holds one word that no test searches for. Row 5000 holds `Alpha Beta gamma`, row 5002 holds `beta alpha`, and row 5003 holds `alpha` and `beta` with two spaces between them. A `fulltext` condition matches the three rows. A `phrase` condition matches rows 5000 and 5003, in which `beta` follows `alpha`. Each column of the table stores that value in one of the shapes that the reader searches:

  | Columns | Shape |
  | --- | --- |
  | `a`, `b`, `c` | A hoisted column with the declaration that Jaeger gives a hoisted string attribute in the `map` layout, `Nullable(String) MATERIALIZED if(mapContains(src, 'k'), src['k'], NULL) CODEC(ZSTD(1))`. It copies the key `k` of the group `src` and is `NULL` in every third row, where `src` has no such key |
  | `m`, `mv`, `r` | A group of attributes in the `map` layout. `r` has no index |
  | `n`, `p` | A group of attributes in the `nested` layout |
  | `e` | The attributes of the events of a span in the `map` layout |
  | `en` | The attributes of the events of a span in the `nested` layout |

- Table `g` has 10,000 rows in 100 granules, and one hoisted column `a` with the declaration and the index of column `a` of table `t`. Every row of one granule, rows 5000 to 5099, holds the value `Alpha Beta gamma`. Every other row holds one word that no test searches for, or `NULL`. T1e and T1f run on this table.
- Table `w` has 10,000 rows in 100 granules. One row holds the value `Alpha-Beta gamma` in three hoisted columns that are declared as the ones of table `t`: `s` and `v`, whose text indexes differ in the tokenizer only, and `u`, which has no index.
- Each test from T1 to T6, except T5g, and each test of T8 runs one condition, first as a `count()` and then under `EXPLAIN indexes = 1`. The condition searches for the words `alpha` and `beta`, except in T8d and T8e, which search for the one word `alpha-beta`. Validation refuses that word, and the word `a-b` of T9e, because a listed word holds no punctuation (§5.3). The three tests therefore show what the SQL does with such a word, and no filter that the API accepts runs them. T9d does the same on a table of its own, which has 10,000 rows in 100 granules and a hoisted column that is declared as `a` of table `t`. The condition is the one that the reader emits for `fulltext` or `phrase`, except in the tests that the table below marks as not emitted by the reader.
- A plan shows a text index in one of two forms. The first form is a `Skip` block, which names the index and gives the number of granules that remain after the index, out of the 100 that the table has. The second form is a `ReadFromTextIndexCount` step, which takes the count from the index and reads no granule of the table; only T5e and T5f on 26.8 have it. A plan with neither form has only the `PrimaryKey` block, which selects every granule.

### A.2 Results

Every condition of T1 to T6 that runs as a `count()` counts the same rows on both versions, and each count is the correct one. On table `t`, a `fulltext` condition counts the 3 rows that hold both words, alone or joined by `OR` with a second `fulltext` condition, and a `phrase` condition counts the 2 rows that hold the words in the searched order. T1b counts 2 rows, because its other condition keeps 2 of the 3 rows. T1g counts 4 rows, because its other condition adds 1 row. T6f counts 2 rows. On table `g`, T1f counts the 100 rows of the granule that holds the words, and T1e counts the other 9,900 rows. "Used" means that ClickHouse reads fewer granules than the 100 that the table has. The cell gives the number of granules that remain after the index, or says that the plan takes the count from the index. "Not used" means that the plan reads all 100 granules. Such a plan has no `Skip` block for a text index, except in T1c, T1e and T1g, where the block names the index and keeps 100 of 100 granules.

| Test | Condition | Text index defined on | 26.3.77 | 26.8.52 |
| --- | --- | --- | --- | --- |
| T1a | `fulltext`, hoisted column | `lower(a)` | used, 1 of 100 granules | used, 1 of 100 granules |
| T1b | the condition of T1a joined by `AND` with the condition `id % 2 = 0` | `lower(a)` | used, 1 of 100 granules | used, 1 of 100 granules |
| T1c | the condition of T1a joined by `OR` with the `fulltext` condition on one key of the map `r`, which is the shape of an attribute that is not qualified with a level | `lower(a)`, and none on `r` | not used | not used |
| T1d | the condition of T1a joined by `OR` with the `fulltext` condition on one key of the map `m` | `lower(a)`, and `lower(m['k'])` | used, 1 of 100 granules after ClickHouse combines the two indexes | used, 1 of 100 granules after ClickHouse combines the two indexes |
| T1e | the condition of T1a under `NOT`, on table `g`, where every row of one granule matches the condition of T1a | `lower(a)` | not used: the plan reads that granule too | not used: the plan reads that granule too |
| T1f | control: the condition of T1a without `NOT`, on table `g` | `lower(a)` | used, 1 of 100 granules, counts 100 rows | used, 1 of 100 granules, counts 100 rows |
| T1g | the condition of T1a joined by `OR` with the condition `id = 7` on the primary key | `lower(a)` | not used | not used |
| T2a | `fulltext`, hoisted column | `b` | not used | not used |
| T2b | `fulltext`, hoisted column | `c` with the preprocessor `lower(c)` | not used | not used |
| T2c | control, not emitted by the reader: `hasAllTokens(c, ?)` without `lower` | the index of T2b | used, 1 of 100 granules | used, 1 of 100 granules |
| T3 | `fulltext`, one key of a map | `lower(m['k'])` | used, 1 of 100 granules | used, 1 of 100 granules |
| T4 | `fulltext`, one key of a map | `mapValues(mv)`, and `arrayMap(x -> lower(x), mapValues(mv))` | not used | not used |
| T5a | `fulltext`, `nested` layout | `n.value`, and `arrayMap(x -> lower(x), n.value)` | not used | not used |
| T5b | `fulltext`, `nested` layout | `p.value` with the preprocessor `lower(p.value)` | not used | not used |
| T5c | `fulltext`, event attribute, `map` layout | `arrayMap(x -> lower(tupleElement(x, 'm')['k']), e)` | not used | not used |
| T5d | `fulltext`, event attribute, `nested` layout | `arrayFlatten(arrayMap(x -> arrayMap(v -> lower(v), tupleElement(x, 'attrs').value), en))` | not used | not used |
| T5e | control, not emitted by the reader: `hasAllTokens(arrayMap(x -> lower(x), n.value), ?)` | the second index of T5a | used, 1 of 100 granules | used, the plan takes the count from the index (`ReadFromTextIndexCount`) |
| T5f | control, not emitted by the reader: `hasAllTokens` over the indexed expression of T5d | the index of T5d | used, 1 of 100 granules | used, the plan takes the count from the index (`ReadFromTextIndexCount`) |
| T5g | control, not emitted by the reader: `hasAllTokens(['alpha one', 'beta two'], ['alpha', 'beta'])`, an array whose two values hold one searched word each | none | returns 1 | returns 1 |
| T6a | `phrase`, hoisted column | `lower(a)`, and `tokens(lower(assumeNotNull(a)))` with the tokenizer `array` | not used | not used |
| T6b | `phrase`, one key of a map | `lower(m['k'])` | not used | not used |
| T6c | `phrase`, `nested` layout | the indexes of T5a | not used | not used |
| T6d | `phrase`, event attribute, `map` layout | the index of T5c | not used | not used |
| T6e | `phrase`, event attribute, `nested` layout | the index of T5d | not used | not used |
| T6f | the condition of T6a joined by `AND` with the condition of T1a. The reader emits it for a caller who writes both operators, and for a `phrase` on a hoisted column that has a text index | the indexes of T6a | used, 1 of 100 granules, counts 2 rows as T6a does, where T1a counts 3 | used, 1 of 100 granules, counts 2 rows as T6a does, where T1a counts 3 |
| T7 | `CREATE TABLE` with the index of T1a, whose expression has the type `Nullable(String)` | `lower(a)` | accepted | accepted |
| T8a | `fulltext`, hoisted column, value `Alpha-Beta gamma` | `lower(s)` with the tokenizer `splitByString` | used, 0 of 100 granules, counts 0 rows | used, 0 of 100 granules, counts 0 rows |
| T8b | `fulltext`, hoisted column, value `Alpha-Beta gamma` | `lower(v)` with the tokenizer `splitByNonAlpha` | used, 1 of 100 granules, counts 1 row | used, 1 of 100 granules, counts 1 row |
| T8c | `fulltext`, hoisted column, value `Alpha-Beta gamma` | none | reads all 100 granules, counts 1 row | reads all 100 granules, counts 1 row |
| T8d | refused by validation: `fulltext` with the one listed word `alpha-beta`, hoisted column, value `Alpha-Beta gamma` | `lower(s)` with the tokenizer `splitByString` | used, 1 of 100 granules, counts 1 row | used, 1 of 100 granules, counts 1 row |
| T8e | refused by validation: `fulltext` with the one listed word `alpha-beta`, hoisted column, value `Alpha-Beta gamma` | none | reads all 100 granules, counts 0 rows | reads all 100 granules, counts 0 rows |
| T9a | `hasPhrase(s, 'alpha beta')` on a constant `s` | none | `UNKNOWN_FUNCTION` | returns 1 |
| T9b | `hasPhrase(s, ['alpha', 'beta'])` on a constant `s` | none | `UNKNOWN_FUNCTION` | `ILLEGAL_TYPE_OF_ARGUMENT`: expected const String, got Array(String) |
| T9c | `hasPhrase(s, materialize('alpha beta'))` on a constant `s` | none | `UNKNOWN_FUNCTION` | `ILLEGAL_COLUMN`: expected const String, got String |
| T9d | not emitted by the reader: `hasPhrase(lower(a), 'alpha beta')` on a hoisted column | `lower(a)` | `UNKNOWN_FUNCTION` | used, 1 of 100 granules, counts 1 row |
| T9e | refused by validation: the listed word `a-b` and the constant value `a b`: first `hasSubstr(tokens(lower('a b')), ['a-b'])`, which is the `phrase` condition of the reader, then `hasPhrase('a b', 'a-b')` | none | returns 0, then `UNKNOWN_FUNCTION` | returns 0, then 1 |
| T10a | `CREATE TABLE` with two text indexes | `lower(a)` twice, with the same tokenizer | refused: `lower(a)` "must not have more than one text index" | refused, same message |
| T10b | `CREATE TABLE` with two text indexes | `lower(a)` twice, with different tokenizers | refused, same message | refused, same message |
| T10c | `CREATE TABLE` with two text indexes | `a`, and `lower(a)` | accepted | accepted |

The controls T2c, T5e and T5f show that three of the unused indexes are valid: each one answers a condition that reads the indexed expression itself. The indexes of T5e and T5f are defined over the values of every key of their groups, and the conditions of T5e and T5f are not the conditions of the reader. The conditions of T5e and T5f do not test the key. They also accept the searched words from the values of different keys: T5g shows that `hasAllTokens` returns 1 for a constant array whose two values hold one searched word each. These indexes do not answer the conditions that the reader emits now (T5a, T5d). Such an index could only narrow the rows before the condition of the reader tests them, and no test ran that combination.

The body does not cite T7 and T10. T7 shows that the index of T1a fits a hoisted column, which is `Nullable`. T10 shows that ClickHouse refuses a second text index on one expression. For that reason, table `t` defines its two indexes on a hoisted column itself on two columns, `b` and `c`, and its two indexes on the values of a nested group on two groups, `n` and `p`.

### A.3 Not tested

- **Link attributes.** The `spans` template declares the attributes of links with the same types as the attributes of events ([`create_spans_table.sql`](../../internal/storage/v2/clickhouse/sql/create_spans_table.sql)), and the reader emits the same condition for both. T5c, T5d, T6d and T6e ran on the event shape only.
- **Index definitions other than the ones in the table.** "No index answers the condition" is shown for the listed definitions. The tests do not show that no other definition exists.
- **A control for seven of the indexes that are not used.** No test shows a condition that the indexes `a_tokens`, `b_plain`, `mv_vals`, `mv_lower`, `n_vals`, `p_pre` and `e_lower` answer. For these seven indexes, the tests do not distinguish an otherwise usable index that cannot answer the reader's condition from an index definition that no condition can use.
- **The tokenizers for every value.** Three statements come from the ClickHouse documentation, and the tests agree with them for the tested values only. The first is that `tokens` splits a value with `splitByNonAlpha` when no tokenizer is named (T6a). The second is that `hasAllTokens` splits the value with `splitByNonAlpha` when no text index is defined on the expression that it reads (T8c, T8e). The third is that `splitByString` with no argument splits at spaces only (T8a, T8d). With a text index on the expression that it reads, `hasAllTokens` takes the words of the value from the index, as T8a and T8d show for `splitByString`. The statement that `splitByNonAlpha` splits no word that validation accepts rests on the same documentation, which says that the tokenizer splits only at ASCII characters that are not letters or digits. The tests run `tokens` and `hasPhrase` on ASCII words only.
- **The Distributed layout with a remote shard.** Every test ran on one `MergeTree` table in one process, and none ran a search through a `Distributed` table whose storage table is on another server.
- **The full statement of the reader.** The tests run each condition in a `count()` over a table that has no partition key and has `id` as its sorting key. No test ran a condition with the table alias, the `DISTINCT` and `LIMIT` clauses of the reader, or the partition and sorting keys of the `spans` template.
- **The hoisted column of the `nested` layout.** The hoisted columns of the tests have the declaration of the `map` layout, and no test ran on the declaration that the `nested` layout gives a hoisted column.
- **Events declared as `Nested(...)`.** The `spans` template declares `events` as `Nested(...)`, and the tests hold the events of a span in one `Array(Tuple(...))` column.
- **Parts written before the index exists, and the cost of the index.** Every test creates the index with the table. The size of an index and its cost on insert were not measured.
- **Other ClickHouse versions.** The two tested versions are the ones named above.
