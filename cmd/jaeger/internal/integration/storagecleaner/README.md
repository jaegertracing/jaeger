# storage_cleaner

This module implements an extension that allows purging the backend storage by making an HTTP POST request to it.

The storage_cleaner extension is intended to be used only in tests, providing a way to clear the storage between test runs. Making a POST request to the exposed endpoint will delete all data in storage. The endpoint has no authentication, so the extension is registered only in the `jaeger-e2e` test binary (`../jaeger-e2e`) and not in the standard Jaeger component set.

See [Architecture Diagram](../README.md) in the parent directory.

# Getting Started

The following settings are required:

- `trace_storage` : name of a storage backend defined in `jaegerstorage` extension

```yaml
extensions:
  storage_cleaner:
    trace_storage: storage_name
```

The optional `storage_extension` setting holds the ID of the `jaeger_storage` extension in which `trace_storage` is looked up, such as `jaeger_storage/a`. It is needed when the configuration declares several `jaeger_storage` extensions, or one that has a name.
