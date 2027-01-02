# api_v3 OpenAPI fixture validation

The JSON snapshots under
`cmd/jaeger/internal/extension/jaegerquery/internal/apiv3/snapshots` pin the
shape of the api_v3 HTTP responses. The Go unit tests compare each response with
its snapshot, so neither the tests nor the module need an OpenAPI validator.

`make lint-openapi` checks those snapshots against the published OpenAPI
document in the `idl` submodule. It runs `openapi-response-validator` from a
container, so the validator library stays out of the Go module. CI runs the same
target.

When adding a snapshot, add its endpoint to `api-v3-fixtures.json`. The check
fails if a snapshot has no mapping, or if a mapping has no snapshot, and then
validates every mapped response body against its operation and status code.

`FindSpans.json` also sets `responseSchema`, because the gateway wraps that
response in `{"result": ...}` at the JSON level while the published document
describes the bare response. The override declares the envelope around
`jaeger.api_v3.FindSpansResponse`. The document is generated in the `jaeger-idl`
submodule, so declaring the wrapper there is a separate IDL change; remove the
override once it lands. Other fixtures use the operation's response schema
directly.
