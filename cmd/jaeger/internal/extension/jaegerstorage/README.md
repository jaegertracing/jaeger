# jaeger_storage

This module implements an extension that allows to configure different storage backends that implement Jaeger Storage API. The usual OpenTelemetry Collector's pipeline of receiver-processor-exporter does not require this because each exporter can be supporting just one storage backend, and many of then can be wired up via the pipeline. But in order to run `jaeger-query` service, which is not a part of the pipeline, we need the ability to access shared storage backend implementations, and this extension serves as such shared container.

See also https://www.jaegertracing.io/docs/latest/storage/.

## Multi-tenancy

The `multi_tenancy` block of this extension holds the tenant list and the name of the tenancy header for every backend of the extension:

```yaml
extensions:
  jaeger_storage:
    multi_tenancy:
      enabled: true
      header: x-tenant        # the default
      tenants: [acme, globex]
    backends:
      some_storage:
        memory:
          max_traces: 100000
```

The block applies to the backends that the extension builds and to the components that use them:

- `jaeger_query` and `remote_storage` check the tenancy header of each request against the block.
- `jaeger_storage_exporter` writes each batch under the tenant of its tenancy header, and rejects a batch without a valid tenant. The pipeline has to carry the header to the exporter, as [the README of the exporter](../../exporters/storageexporter/README.md#multi-tenancy) describes.
- A memory backend keeps the traces of each tenant apart, and requires a non-empty `tenants` list.
- A gRPC backend sends the tenant to the remote storage server in the tenancy header.

A `multi_tenancy` block on `jaeger_query`, on `remote_storage` or inside a gRPC backend is deprecated. Such a block is still used, with a warning in the log, while the block of this extension is not enabled. It configures only the component that it belongs to: a memory backend does not receive it, and returns an error for every call that names a tenant until the block moves to this extension. When both blocks are enabled, the block of this extension is used, and the deprecated block is ignored with a warning.

The feature gate `jaeger.tenancy.config.rejectLegacyLocations` turns the warning into an error: with `--feature-gates=jaeger.tenancy.config.rejectLegacyLocations`, a configuration that enables a deprecated block fails validation.
