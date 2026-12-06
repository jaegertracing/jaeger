# Multi-cluster and multi-region deployments

Jaeger does not combine search results from independent storage backends. In the `jaeger_query` extension, `storage.traces` names one required primary backend, and `storage.traces_archive` optionally names an archive backend. Registering several backends in `jaeger_storage` makes them available for these roles; it does not make the query service fan a search out to all of them.

Choose a deployment topology based on whether a single global trace view or regional isolation is more important.

## Central storage for a global view

Send telemetry from each Kubernetes cluster or region to the same Jaeger storage backend, either directly or through Jaeger collectors and remote storage. This gives one query service a complete view of traces that reach that storage and is the simplest way to inspect a trace that crosses cluster boundaries.

Before using this topology, consider network reliability and cost, data-residency requirements, storage capacity, and the availability of the shared storage. Secure the connections between remote collectors and the central backend.

## Independent Jaeger installations for isolation

Run a separate Jaeger installation and storage backend in each cluster or region when telemetry must remain local or a shared backend is not practical. Each query service then searches only its own storage. There is no built-in global query across those installations; use separate bookmarks or an external portal that links to the appropriate Jaeger UI.

A distributed trace is visible in a particular installation only when all of its relevant spans are exported to that installation's storage. Propagate trace context between services as usual, and route the spans of cross-cluster calls consistently if they must be reconstructed in one place.

## Identifying the source cluster

Set OpenTelemetry resource attributes such as `k8s.cluster.name` and `cloud.region` at the collector or instrumentation layer. Where the storage backend indexes those attributes, they can help filter and investigate traces from different clusters. They do not cause Jaeger to merge independent stores.

## Related configuration

- `jaeger_query.storage.traces` selects the primary trace store.
- `jaeger_query.storage.traces_archive` selects an optional archive store.
- `jaeger_storage.backends` defines the named storage backends available to Jaeger.

For the exact backend and connection settings, use the configuration examples for the selected storage implementation.
