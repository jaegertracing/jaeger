# jaeger_query

This extension implements traditional `jaeger-query` service (including Jaeger UI). Because it is not a part of the collector pipeline, it needs access to a storage backend, which can be potentially shared with an exporter (e.g. in order to implement the `all-in-one` functionality). For this reason it depends on the [jaeger_storage](../jaegerstorage/) extension.

## Configuration

This is work in progress, most of the usual settings of `jaeger-query` are not supported yet.

```yaml
jaeger_query:
    trace_storage: cassandra_primary
    trace_archive: cassandra_archive
    dependencies: memstore
    metrics_store: prometheus_store
```

The optional `storage_extension` setting holds the ID of the `jaeger_storage` extension in which the storages named under `storage` are looked up, such as `jaeger_storage/a`. The extension also provides the `multi_tenancy` block that `jaeger_query` checks requests against. Without the setting `jaeger_query` uses the extension with the ID `jaeger_storage`, which then has to be the only `jaeger_storage` extension of the configuration. The setting is needed when the configuration declares several `jaeger_storage` extensions, or one that has a name. [The README of the extension](../jaegerstorage/README.md#several-jaeger_storage-extensions) has an example.

The `request_timeout` setting limits the duration of one request to the query API, over HTTP or gRPC. The default is `60s`, and the value must be above 0. A client can set a shorter deadline for its own request. A request that is stopped at its deadline fails with the gRPC status `DEADLINE_EXCEEDED` or the HTTP status 504. A request can last longer than the limit when the storage backend does not stop its query at the deadline. On ClickHouse, a limit above `5m` gives more time only to a query that is sent over HTTP and starts to return its response within 5 minutes, because the driver fails every other query after that time. The setting does not apply to the UI, the AI and MCP endpoints, the OTLP proxy, or the gRPC health and reflection services.

### HTTP dependency queries

`GET /api/v3/dependencies` requires two RFC3339 timestamps, `startTime` and
`endTime`. The end must be later than the start. To query one day, use
`/api/v3/dependencies?startTime=2026-10-26T00:00:00Z&endTime=2026-10-27T00:00:00Z`.

The storage backend determines whether records exactly at either boundary
are included. Adjacent queries can count a record twice or miss it.
See [RFC 0027](../../../../../docs/rfc/0027-time-range-semantics.md) for backend differences.

Both this endpoint and the v3 `GetDependencies` gRPC method sum call counts
across snapshots for each parent-child pair. Calls in the opposite direction
count as a separate pair.

The following defaults apply only to this HTTP endpoint. Each setting must be positive.

```yaml
jaeger_query:
  dependency_query:
    max_lookback: 720h
    max_results: 10000
```

- `max_lookback` limits the width of the requested time range. A wider request
  returns HTTP 400 before Jaeger queries storage.
- `max_results` limits the number of distinct parent-child pairs in a response.
  If the pair count exceeds the limit, Jaeger returns HTTP 400 with no partial
  results. Retry with a narrower time range.
  The storage reader still loads the matching links before Jaeger counts pairs.

## Authentication and data policy

`jaeger-query` has no login of its own. The deployment pattern that gives it per-user
behavior, an identity-aware proxy in front of the query port and an authenticator extension
that turns its headers into a caller, is described on the website's
[security page](https://www.jaegertracing.io/docs/latest/deployment/security/). This section
records what the code guarantees to such an extension.

An authenticator extension implements the collector's `extensionauth.Server` interface. The
extension in `jaeger_query` that resolves `query_interceptors` from the collector host also
resolves the authenticator, so an installation builds both into its own Jaeger binary.
`http.auth` applies the authenticator to every route on the port; `ai.auth` applies it to the
AI surfaces alone. The authenticator sees headers and the query parameters listed in
`request_params`, never the URL path.

A `query_interceptors` extension runs around every trace query the query service executes,
whether the request came from the UI, the REST API or an MCP tool, and reads the caller from
the request context. The tool calls that a chat turn makes are the exception: the agent dials
the turn-scoped MCP endpoint with no credentials, and the caller admitted on the chat request
is not carried onto those calls, so an interceptor sees an anonymous caller there.

The `bearer_token_propagation` and `header_forwarding` settings are a different mechanism:
they pass selected headers through to the storage backend, for a backend that does its own
per-user authorization, and do not authenticate anything in Jaeger. When a request
carries a `header_forwarding` header more than once, each value is forwarded as its own
header line or gRPC metadata value, in the order received. The feature gate
`jaeger.query.headerForwarding.forwardAllValues` controls this, and
`--feature-gates=-jaeger.query.headerForwarding.forwardAllValues` makes the query server
forward only the first value.
