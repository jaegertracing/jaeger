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

The `max_trace_ids_per_query` setting limits the number of trace IDs in one `GetTraces` request of `api_v3`. The default is `10000`, and the value must be above 0. A request with more trace IDs fails with the gRPC status `INVALID_ARGUMENT`. The limit also applies to `FindTraces`, so a search that finds more traces than the limit fails in the same way.

The `request_timeout` setting limits the duration of one request to the query API, over HTTP or gRPC. The default is `60s`, and the value must be above 0. A client can set a shorter deadline for its own request. A request that is stopped at its deadline fails with the gRPC status `DEADLINE_EXCEEDED` or the HTTP status 504. A request can last longer than the limit when the storage backend does not stop its query at the deadline. On ClickHouse, a limit above `5m` gives more time only to a query that is sent over HTTP and starts to return its response within 5 minutes, because the driver fails every other query after that time. The setting does not apply to the UI, the AI and MCP endpoints, the OTLP proxy, or the gRPC health and reflection services.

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
