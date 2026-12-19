# RFC 0021: SPM Dimension Filtering

- **Status:** Partially Implemented, M1–M2 done
- **Author:** [ChaitanyaD48](https://github.com/ChaitanyaD48)
- **Created:** 2026-05-15
- **Last Updated:** 2026-12-20
- **Issue:** [#7433: Filter metrics on page by tag](https://github.com/jaegertracing/jaeger/issues/7433)

## Abstract

We propose operator-declared dimension filtering for Service Performance
Monitoring (SPM) backed by Prometheus or Elasticsearch/OpenSearch. Operators
declare filterable dimensions in Jaeger's configuration, clients retrieve those
declarations through a new endpoint, and selected values become exact-match
PromQL label selectors or Elasticsearch term queries. The Monitor page of the
Jaeger UI offers one dropdown per dimension.

## 1. Motivation

The Service Performance Monitoring (SPM) page in the Jaeger UI surfaces
call-rate, error-rate, and latency metrics aggregated by service. Today the
only filterable axis (beyond service name and span kind) is the time range.
Operators who emit metrics for multiple environments — `prod`, `staging`,
`dev` — into a single Prometheus backend cannot scope the SPM view to one
environment. The community workaround has been to run a duplicate Jaeger
deployment per environment, which is operationally expensive and defeats the
purpose of a centralised observability stack.

[#7433](https://github.com/jaegertracing/jaeger/issues/7433) requests SPM
filtering with API changes and support for Prometheus and
Elasticsearch/OpenSearch. This RFC covers the backend API, both groups of
backends, and the UI: filtering metrics by configured dimensions such as
deployment environment. Filtering by any tag and dynamic discovery of
dimensions or their values are outside this proposal's implementation scope.

### Why PromQL Constrains the Design

PromQL is not SQL. A query like

```
sum(rate(calls{service_name="cart"}[5m])) by (service_name)
```

can only filter on labels that exist on the stored time series. The
spanmetrics connector aggregates spans using its default dimensions and any
additional attributes listed in its
[`dimensions:`](https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/main/connector/spanmetricsconnector#configurations)
configuration. An attribute discarded during aggregation cannot be
recovered by a later metrics query. Additional filterable attributes must
therefore be preserved as dimensions when generating span metrics.

Prometheus supports discovering existing label names and values through its
[HTTP API](https://prometheus.io/docs/prometheus/latest/querying/api/#querying-metadata).
Dynamic discovery is possible for retained labels; it cannot recover
discarded attributes. This proposal chooses operator-declared dimensions
to provide a server-side allowlist and optional bounded value lists without
adding discovery queries.

### Backend Asymmetry

Prometheus can filter only on the attributes that were kept when the span
metrics were generated. Elasticsearch/OpenSearch and ClickHouse compute the
metrics from stored spans, so they can filter on any stored attribute. This
proposal still limits Elasticsearch/OpenSearch to declared dimensions, so that
both backends have the same API and UI. Filtering by any tag needs a different
product experience and was
[deferred in #7433](https://github.com/jaegertracing/jaeger/issues/7433).
ClickHouse returns an empty dimension list and rejects filters. The API
contract is that the backend advertises which dimensions are filterable,
and clients send filters that match the advertised set.

## 2. Proposed Design

We propose a **pre-configured** dimension-filter capability for SPM
metrics, including the environment-filtering use case described in #7433.

### Mechanism

The steps below describe Prometheus. Steps 2, 3 and 5 are the same for
Elasticsearch/OpenSearch, and [its own section](#elasticsearchopensearch)
describes the rest.

1. **Operator declares the filterable dimensions in the Jaeger backend
   YAML**, under the Prometheus metric backend:

   ```yaml
   metric_backends:
     some_metrics_storage:
       prometheus:
         endpoint: http://prometheus:9090
         extra_dimensions:
           - name: deployment.environment
             display_name: Environment
             values: [prod, staging, dev]
   ```

   The same names must already appear in the spanmetrics connector's
   `dimensions:` list — this is the operator's responsibility and is
   identical in spirit to the existing requirement that span-kind and
   service-name labels exist on the metrics.

   Configuration validation rejects names that translate to the reserved
   labels `service_name`, `span_kind`, `status_code`, `span_name`, `job`,
   `instance`, `le`, or `__name__`, and names that collide after
   dot-to-underscore translation. Leading, trailing, or consecutive dots and
   underscores (including mixed pairs such as `._`) are rejected so label
   selectors match exported labels with either setting of
   `PermissiveLabelSanitization`. Allowed-value lists must not contain empty
   strings. An omitted or empty list still permits free-text values.

2. **The Jaeger Query backend exposes the declared dimensions** via a new
   endpoint:

   ```
   GET /api/metrics/dimensions
   → [
       { "name": "deployment.environment",
         "displayName": "Environment",
         "values": ["prod", "staging", "dev"] }
     ]
   ```

   The UI calls this on Monitor-page load and renders one dropdown per
   dimension that has a list of values. The backend supplies the dimension
   list, so clients do not need a separate UI-config-JSON declaration.

   The Prometheus reader defaults an omitted `display_name` to `name` and
   returns a defensive copy of the dimensions, including each values list.

3. **Selected filter values are sent on the metrics endpoints** as repeated
   `filter=key:value` query params:

   ```
   GET /api/metrics/calls?service=cart
     &filter=deployment.environment:prod
   ```

   The Go API surface gains a `Filters map[string]string` on
   `metricstore.BaseQueryParameters`. The HTTP parser reuses the existing
   `key:value` convention from trace search's `?tag=` parameter.

4. **The Prometheus reader injects the filters as PromQL label selectors**,
   in the same position and pattern as the existing `span_kind` selector:

   ```
   sum(rate(calls{service_name=~"cart",
                  span_kind=~"SPAN_KIND_SERVER",
                  deployment_environment="prod"}[10m]))
     by (service_name)
   ```

   The reader rejects unknown filter keys before sending any Prometheus
   request, including when called directly without HTTP validation. A mix
   of valid and unknown keys rejects the entire query.

   **Compatibility requirement:** dimension filtering currently requires
   labels stored with underscore translation. For example, the configured
   dimension `deployment.environment` is queried as
   `deployment_environment="prod"`. Use an ingestion pipeline that stores
   that underscore label, such as the Prometheus exporter's
   `UnderscoreEscapingWithSuffixes` or `UnderscoreEscapingWithoutSuffixes`
   translation strategy. Metric name suffixes must also match the reader's
   existing `normalize_calls` and `normalize_duration` settings.

   Strategies such as `NoUTF8EscapingWithSuffixes` and `NoTranslation` can
   preserve dotted label names, depending on scrape negotiation. Stored
   dotted labels are not supported by this implementation; querying the
   underscore name instead normally returns no matching series. Jaeger
   does not discover the ingestion translation strategy. Supporting those
   labels would require a reliable mapping to stored label names and
   quoted PromQL label identifiers. See the
   [exporter documentation](https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/main/exporter/prometheusexporter/README.md#metric-names-and-labels-normalization).

   Values are emitted with Go's `%q` (which produces PromQL-compatible string literals)
   and the matcher is `=` (exact), not `=~` (regex), to keep the attack
   surface and cardinality predictable.

5. **The HTTP handler validates each request's filters** against
   `Reader.GetDimensions(ctx)` before invoking the reader:

   - Unknown filter keys → 400.
   - Malformed URL query encoding → 400, without using partially parsed filters.
   - Filters requested with no dimensions configured → 501 (`errors.ErrUnsupported`).
   - Values not in the declared `Values:` set (when configured) → 400.
   - Free-text values containing ASCII control characters (including DEL),
     double quotes, or backslashes → 400 (length capped at 256).
   - Unexpected failures retrieving dimensions → 500.
   - Disabled metrics backend → 501.

   Filters are validated in alphabetical key order so requests with multiple
   invalid filters report the same first error. Unknown-key errors list
   available dimensions in configuration order.

   Readers also enforce the filter contract for direct callers, as required
   by ADR-013: Prometheus rejects unknown keys, and enabled readers without
   dimension filtering reject non-empty filters with an error wrapping
   `errors.ErrUnsupported`. The dimensions endpoint itself returns 500 on
   unexpected discovery failures and 501 for unsupported discovery.

### Elasticsearch/OpenSearch

The operator declares the dimensions under the metric backend:

```yaml
metric_backends:
  some_metrics_storage:
    elasticsearch: # or opensearch
      server_urls: [http://elasticsearch:9200]
      extra_dimensions:
        - name: deployment.environment
          display_name: Environment
          values: [prod, staging, dev]
```

- **Configuration.** Only a metric backend accepts `extra_dimensions`. A trace
  backend that declares it fails at startup, because it would have no effect
  there. A configuration that shares the whole backend block between traces and
  metrics through a YAML anchor has to share the inner block with a merge key
  (`<<: *anchor`) instead.
- **Fields searched.** A filter searches the span tags and the process tags,
  which hold the span and the resource attributes. Both stored forms are
  searched: the object form, in which the dots of the key are replaced, and the
  nested form. The `tags_as_fields` setting chooses the form when a span is
  written, and it can change over the life of an index. Span events (log
  fields) are not searched.
- **Matching.** The value is compared exactly, with a `term` query. The
  structured filters of trace search (RFC 0005) already compare attributes this
  way, and the two readers share that code. The older `tag` search of traces
  treats the value as a regular expression and is not used.
- **Attribute on both levels.** A span matches when its own attribute or its
  resource attribute has the value. The spanmetrics connector takes one value
  per span, so the two backends can give different results for spans on which
  the two levels disagree.
- **Error rate.** The filter applies to the numerator and the denominator, as
  for Prometheus.
- **Values.** Every dimension needs a non-empty `values` list. The UI shows a
  control only for a dimension that has values, so free text is not supported
  for now. This is stricter than Prometheus. A value must not be empty or
  longer than 256 characters, because the index mapping does not index longer
  values (`ignore_above`).
- **Names.** Names follow the same pattern as for Prometheus. The reserved names
  are `service.name`, which is not stored as a tag, and `span.kind` and `error`,
  on which the metrics queries already select. Reserved names and duplicates are
  compared after dot replacement, because names that become equal share one
  object field.
- **Enforcement.** The reader rejects undeclared names and unlisted values before
  it queries the storage, also when it is called without the HTTP API. Filters
  without any configured dimension are rejected with `errors.ErrUnsupported`.

Without `extra_dimensions` the queries do not change. The setting does not
affect stored data, and an operator turns filtering off by removing it.

### Naming

The Go field is `Filters` (not `Tags` or `Dimensions`) and the HTTP param is
`?filter=k:v`. This deliberately:

- Avoids the existing `?tag=k:v` parameter used by `/api/traces`, which has
  unrelated semantics for trace search.
- Reads naturally in code: `params.Filters["deployment.environment"]`.

The OTel-ecosystem word "dimensions" is reserved for the **declaration** of
the filterable set (matching the spanmetrics connector vocabulary), not for
the runtime values passed in by callers.

## 3. Consequences

### Positive

- Clients can query metrics for one environment through a shared Jaeger
  deployment, also in the Monitor page.
- The new API surface (`Filters`, `?filter=`, `/api/metrics/dimensions`) is
  additive and backwards-compatible. Existing clients that don't pass
  filters are unaffected; existing readers that don't implement filter
  semantics return an empty dimension list, so the UI shows no dropdowns.
- The design makes the requirement to retain attributes during aggregation
  explicit while leaving discovery of existing labels as possible future
  work.
- Operators can configure a closed set of values for bounded dropdowns
  without querying Prometheus for label values on every page load.

### Negative

- With Prometheus, operators must keep `extra_dimensions:` in the Jaeger config in sync with
  `dimensions:` in their spanmetrics connector config. There is no
  cross-validation across the two configs (they live in different process
  spaces). A declared dimension whose label is absent from the stored
  metrics can produce no matching series.
- Dynamic discovery of dimensions and values is not included.
- With Prometheus, dimension filters require underscore-translated stored labels. Pipelines
  that retain dots in label names are not supported.
- Asymmetric backend support: the ClickHouse metricstore does not support
  dimensions. It rejects non-empty filters with `errors.ErrUnsupported` and
  returns an empty dimension list from `GetDimensions`, so the UI shows no
  dropdowns.
- With Elasticsearch/OpenSearch, every filter adds two nested queries to each
  metrics query.
- The disabled metricstore returns `ErrDisabled` from `GetDimensions` as
  well as the three existing query methods, which maps to HTTP 501. Clients
  must handle this just as they handle 501 from `/api/metrics/calls` today.

## 4. Alternatives Considered

### A. Dynamic discovery through the Prometheus HTTP API

Discover label names and values through Prometheus's `/api/v1/labels` and
`/api/v1/label/<label_name>/values` endpoints, scoped to the relevant span
metrics, and let users select filters from those results.

**Pros**: Avoids duplicating available label names and values in Jaeger's
configuration and reflects labels already present on stored metrics.

**Cons**: Requires discovery queries and decisions about which labels to
expose, value cardinality, caching, and dropdown behavior. It still cannot
recover attributes discarded during span-to-metrics aggregation. Deferred
in favor of an explicit operator-controlled allowlist for this proposal;
it remains a feasible extension for existing labels.

### B. Operator declares dropdowns in the UI-config JSON only

Put the dimension list in `config-ui.json`, the same file that defines the
menu and other UI options. The backend accepts whatever the UI sends without
validating against an allowlist.

**Pros**: Zero new backend config; one declaration site.

**Cons**: The backend trusts the client. Anyone with HTTP access to the
metrics API can pass arbitrary label selectors into PromQL, which is both a
security concern (label-cardinality DoS, query-shape probing) and a
maintenance hazard (no server-side validation means typos succeed silently
and produce subtly wrong results). Rejected.

### C. Declare in both backend YAML and UI-config JSON

Declare names in backend YAML (for validation) and dropdown definitions
(display names, allowed values) in UI-config JSON.

**Pros**: Cleanest separation of concerns between API-surface and UI
rendering.

**Cons**: Two configs the operator must keep in lockstep — three when you
count the spanmetrics connector. Doubles the surface area for
silent-misconfiguration regressions. Rejected.

### D. Inject into `JAEGER_BACKEND_CAPABILITIES`

The static-asset handler already injects a `JAEGER_BACKEND_CAPABILITIES`
JSON object into `index.html`. We could extend that with a
`spmDimensions` field.

**Pros**: Symmetric with the existing capabilities-injection mechanism;
no extra round-trip on page load.

**Cons**: The capabilities object today carries booleans
(`archiveStorage`, `metricsStorage`, …) — short, static, page-load-cached
values. Dimension lists are richer, may change at runtime if the operator
hot-reloads config, and are only relevant to the Monitor page (not the
trace-search or dependency pages). A dedicated endpoint is a better fit
for the access pattern, and keeps the HTML payload lean. Rejected.

## 5. Implementation Plan

- ✅ **M1 — API and Prometheus.** Delivered in
  [#8579](https://github.com/jaegertracing/jaeger/pull/8579), which added the
  shared `Dimension`, `Filters` and `GetDimensions` API, the Prometheus
  `extra_dimensions` configuration and label selectors, the dimensions
  endpoint, and the validation of filters on metrics requests. Backends without
  support reject filters.
- ✅ **M2 — UI.** Delivered in
  [jaeger-ui#4916](https://github.com/jaegertracing/jaeger-ui/pull/4916), which
  added the dropdowns to the Monitor page.
- **M3 — Elasticsearch/OpenSearch.** Move the exact attribute matcher of the
  trace reader to `internal/storage/elasticsearch/query`, where the metrics
  reader can use it without depending on the span reader. Add the
  configuration, and apply the filters in the metrics queries.

## 6. Test Plan

### Unit tests (automated, in CI)

- `internal/storage/metricstore/prometheus/metricstore/reader_test.go`
  - Single filter selector emitted in PromQL for latencies, calls, and
    errors (both numerator and denominator).
  - Multiple filters emitted in deterministic alphabetical order.
  - Unknown-only and mixed valid/unknown filters return an error without
    sending a Prometheus request for latencies, calls, and errors.
  - Underscore label translation: one or multiple dots become underscores;
    existing underscores remain unchanged.
  - Values containing characters that need PromQL string escaping (e.g.
    `"`) emitted via `%q` without breaking the query.
  - Empty `Filters` produces PromQL byte-identical to today (no regression).
  - No configured dimensions → `errors.ErrUnsupported` for filtered queries.
  - `GetDimensions` deep-copies dimensions and values and defaults display names.
- `internal/storage/metricstore/elasticsearch`
  - Golden files of the latencies, calls and errors requests, with and without
    filters.
  - No configured dimensions, unknown dimensions and unlisted values are
    rejected without querying storage.
  - Configuration rules: names, reserved names, collisions after dot
    replacement, and values.
- ClickHouse reader tests
  - Non-empty filters → `errors.ErrUnsupported` without querying storage,
    for latencies, calls, and errors.
- `internal/config/promcfg/config_test.go`
  - Valid `extra_dimensions:` config validates.
  - Invalid name (regex violation) → error.
  - Duplicate names, including collisions after translation → error.
  - Reserved labels, including names that translate to them → error.
  - Leading, trailing, or repeated separators, including mixed dot/underscore
    pairs → error; ordinary dotted and underscored names remain valid.
  - Empty strings in allowed-value lists → error.
- `cmd/jaeger/internal/extension/jaegerquery/internal/query_parser_test.go`
  - Single `?filter=k:v` parsed into `Filters` map.
  - Repeated `?filter=k:v` parsed into the map.
  - Malformed (missing colon, empty value) → 400.
- `cmd/jaeger/internal/extension/jaegerquery/internal/http_handler_test.go`
  - `GET /api/metrics/dimensions` happy path.
  - `ErrDisabled` → 501.
  - Unexpected `GetDimensions` failure on a filtered metrics request → 500.
  - Unexpected `GetDimensions` failure on `/api/metrics/dimensions` → 500.
  - Filters on a backend without dimensions → 501 without querying metrics.
  - Malformed URL query encoding → 400 without calling the reader.
  - Unknown-key errors list configured dimensions in configuration order.
  - Multiple invalid filters report the first error in alphabetical key order.
  - Unknown filter key → 400 (mock advertises a different dimension set).
  - Value not in `Values:` → 400.
  - Free-text value containing a control character, including DEL → 400.
  - Valid filter ⇒ underlying mock receives `Filters` map populated.

### Elasticsearch/OpenSearch integration test (automated, in CI)

`internal/storage/integration/es_metrics_filter_test.go` runs against every
supported version. It stores `prod` and `staging` spans with different counts,
error ratios and durations through the trace writer, and compares calls, errors
and latencies with and without filters. It covers span and resource attributes
in the object and the nested form, and checks that a value is not read as a
pattern and that event attributes do not match.

### Manual verification with Prometheus

1. Build the current branch and run Jaeger with Prometheus, using the SPM
   sample configuration. Enable `extra_dimensions` for
   `deployment.environment` with `values: [prod, staging, dev]`, and add
   that dimension to the spanmetrics connector. Set the Prometheus
   exporter's `translation_strategy: UnderscoreEscapingWithSuffixes`,
   matching `normalize_calls: true` and `normalize_duration: true`.
2. Send spans for the **same service**, `microsim-server`, with the span
   attribute `deployment.environment` set to either `prod` or `staging`.
   Use different traffic profiles so an ignored filter cannot pass the
   check: for example, 20 spans/second with 10% errors and 10ms duration
   in prod, versus 10 spans/second with 40% errors and 100ms duration in
   staging. For explicit latency histograms, use buckets including 5ms,
   10ms, 50ms, and 100ms. With 2s metric flush and scrape intervals, send
   traffic for at least 90s before comparing a 60s window with 30s rates.
3. Confirm `GET /api/metrics/dimensions` returns the declared dimension,
   and the stored metrics contain `deployment_environment` labels for
   both environments.
4. Query each endpoint with the real `filter=key:value` syntax. Use the
   same end time and query window for each comparison:

   ```bash
   spm_end_ts="$(date +%s)000"
   for environment in prod staging; do
     for metric in calls errors latencies; do
       curl -fsS -G "http://localhost:16686/api/metrics/$metric" \
         --data-urlencode 'service=microsim-server' \
         --data-urlencode "endTs=$spm_end_ts" \
         --data-urlencode 'lookback=60000' \
         --data-urlencode 'step=5000' \
         --data-urlencode 'ratePer=30000' \
         --data-urlencode 'quantile=0.95' \
         --data-urlencode "filter=deployment.environment:$environment"
     done
   done
   ```

   `quantile` is used by the latencies endpoint. Compare against requests
   without `filter`: prod and staging should have distinct call rates,
   error rates, and latency percentiles. Their call rates should sum to
   the unfiltered call rate; error rates should reflect each environment's
   own failures and calls.
5. Inspect Jaeger's debug query logs or enable Prometheus's
   `global.query_log_file`. Each filtered query must contain the selected
   `deployment_environment="prod"` or `deployment_environment="staging"`
   selector. For errors, check both the numerator and denominator. For
   latencies, check the histogram bucket selector before aggregation.
6. Repeat the negative requests for calls, errors, and latencies, supplying
   `quantile=0.95` for latencies:

   ```bash
   curl -sS -i -G 'http://localhost:16686/api/metrics/calls' \
     --data-urlencode 'service=microsim-server' \
     --data-urlencode 'filter=bogus:x'
   curl -sS -i -G 'http://localhost:16686/api/metrics/calls' \
     --data-urlencode 'service=microsim-server' \
     --data-urlencode 'filter=deployment.environment:hacker'
   ```

   Both return 400, with unknown-dimension and disallowed-value errors,
   respectively, and do not execute a Prometheus query. A free-text
   dimension's control-character values also return 400.
7. With metrics disabled, `GET /api/metrics/dimensions` and filtered
   metrics requests return 501.

`filter.deployment.environment=prod` is not the filter parameter. It is
ignored by this parser, so a 200 response to that spelling does not verify
filtering. Record the actual responses and selectors from the corrected
requests when reporting manual-test results.

## 7. Future Improvements

- **Filtering by any tag, and free-text values.** Elasticsearch/OpenSearch can
  support both, but they need a different UI.
- **ClickHouse filtering.** Apply filters in ClickHouse metric queries and
  advertise supported dimensions in a separate backend change.
- **Dynamic label discovery.** Explore discovering existing labels and
  values, with cardinality limits, caching, and UI behavior designed
  explicitly. Attributes must still be retained during aggregation.

## 8. References

- [Issue #7433](https://github.com/jaegertracing/jaeger/issues/7433) — the
  SPM filtering request addressed by this proposal.
- [OpenTelemetry Collector Contrib — spanmetrics connector
  configuration](https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/main/connector/spanmetricsconnector#configurations).
- [OpenTelemetry → Prometheus translator — label name normalisation](https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/main/pkg/translator/prometheus#metric-name).
- `internal/storage/v1/api/metricstore/interface.go` — Reader interface, including the new `GetDimensions` and `Filters`.
- `internal/config/promcfg/config.go` — `ExtraDimensions` configuration.
- `internal/storage/metricstore/prometheus/metricstore/reader.go` — PromQL injection.
- `internal/storage/metricstore/elasticsearch` — Elasticsearch/OpenSearch configuration and queries.
- `cmd/jaeger/internal/extension/jaegerquery/internal/http_handler.go` — request validation and the new `/api/metrics/dimensions` endpoint.
