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

The `max_spans_per_page` setting limits the number of spans in one page of a response to `FindSpans`, the search for spans by filter. The default is `10000`, and the value must be above 0. A request with a larger `page_size` gets a page of at most this many spans. On Elasticsearch and OpenSearch, a page also stays below the `max_doc_count` setting of the storage, so an operator who raises `max_spans_per_page` raises `max_doc_count` and the index setting `index.max_result_window` as well. With the remote storage server of Jaeger, a page holds at most 10,000 spans even when `max_spans_per_page` is higher, because that server has its own fixed maximum. A page that is shorter than requested carries a page token when more spans match, unless the feature gate `jaeger.query.pagination` is disabled.

The `max_traces_per_page` setting limits the number of traces in one response to a search for traces by filter, such as `FindTraceSummaries`. It does not limit the number of trace IDs that a request contains. The default is `10000`, and the value must be above 0. A larger `page_size` is reduced to this value. A larger `search_depth`, which a request sets instead of `page_size` when it does not paginate, is rejected. A request with neither gets at most 100 traces, or fewer when the setting is lower.

The storage can limit a search for traces further:

- The ClickHouse storage reduces a larger page to its own setting `max_search_depth` and rejects a larger search depth. When `max_search_depth` is below 100, lower `max_traces_per_page` to it, or a request without a search depth is rejected. The ClickHouse server also rejects a search for more than about 1,400 trace summaries, because the text of the query exceeds the default value of the server setting `max_query_size`. To get more trace summaries, raise `max_traces_per_page`, `max_search_depth`, and the server settings `max_query_size` and `max_ast_elements` as needed.
- Elasticsearch and OpenSearch reject a search that needs more buckets than the cluster setting `search.max_buckets` allows, which is 65,536 by default in Elasticsearch 8. A search needs one bucket for each trace, and a search for trace summaries also needs one for each service of each trace.
- The remote storage server of Jaeger rejects a search depth above 10,000, because that server has its own fixed maximum. When `max_traces_per_page` is above 10,000, it also rejects a `page_size` above 10,000 if the storage behind it cannot return pages, because the query service then sends the page size as the search depth.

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
