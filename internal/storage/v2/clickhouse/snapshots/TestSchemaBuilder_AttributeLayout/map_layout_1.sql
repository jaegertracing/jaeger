CREATE TABLE
    IF NOT EXISTS spans (
        id String,
        trace_id String,
        trace_state String,
        parent_span_id String,
        name String,
        kind String,
        start_time DateTime64 (9),
        status_code String,
        status_message String,
        duration Int64,
        bool_attributes Map(String, Bool),
        double_attributes Map(String, Float64),
        int_attributes Map(String, Int64),
        str_attributes Map(String, String),
        complex_attributes Map(String, String),
        events Nested (
            name String,
            timestamp DateTime64 (9),
            bool_attributes Map(String, Bool),
            double_attributes Map(String, Float64),
            int_attributes Map(String, Int64),
            str_attributes Map(String, String),
            complex_attributes Map(String, String)
        ),
        links Nested (
            trace_id String,
            span_id String,
            trace_state String,
            bool_attributes Map(String, Bool),
            double_attributes Map(String, Float64),
            int_attributes Map(String, Int64),
            str_attributes Map(String, String),
            complex_attributes Map(String, String)
        ),
        service_name String,
        resource_bool_attributes Map(String, Bool),
        resource_double_attributes Map(String, Float64),
        resource_int_attributes Map(String, Int64),
        resource_str_attributes Map(String, String),
        resource_complex_attributes Map(String, String),
        scope_name String,
        scope_version String,
        scope_bool_attributes Map(String, Bool),
        scope_double_attributes Map(String, Float64),
        scope_int_attributes Map(String, Int64),
        scope_str_attributes Map(String, String),
        scope_complex_attributes Map(String, String),
        -- span_hash hashes the content of the span. It is part of the sort key so that
        -- ReplacingMergeTree collapses the rows of a retried write that carry the same
        -- span, while two spans that share a span ID but differ in content are kept apart.
        -- The default is unique per row, so a writer of an earlier version, which does not
        -- send the column, never makes two of its spans collapse into one.
        span_hash FixedString(16) DEFAULT reinterpretAsFixedString(generateUUIDv4()),
        `span_str` Nullable(String) MATERIALIZED if(mapContains(str_attributes, 'gen_ai.request.model'), str_attributes['gen_ai.request.model'], NULL) CODEC(ZSTD(1)),
        `span_int` Nullable(Int64) MATERIALIZED if(mapContains(int_attributes, 'gen_ai.usage.input_tokens'), int_attributes['gen_ai.usage.input_tokens'], NULL) CODEC(ZSTD(1)),
        `span_double` Nullable(Float64) MATERIALIZED if(mapContains(double_attributes, 'ratio'), double_attributes['ratio'], NULL) CODEC(ZSTD(1)),
        `span_bool` Nullable(Bool) MATERIALIZED if(mapContains(bool_attributes, 'cached'), bool_attributes['cached'], NULL) CODEC(ZSTD(1)),
        `resource_str` Nullable(String) MATERIALIZED if(mapContains(resource_str_attributes, 'gen_ai.request.model'), resource_str_attributes['gen_ai.request.model'], NULL) CODEC(ZSTD(1)),
        `resource_int` Nullable(Int64) MATERIALIZED if(mapContains(resource_int_attributes, 'shard'), resource_int_attributes['shard'], NULL) CODEC(ZSTD(3)),
        `index` Nullable(String) MATERIALIZED if(mapContains(resource_str_attributes, 'it\'s a \\key'), resource_str_attributes['it\'s a \\key'], NULL) CODEC(ZSTD(1)),
        INDEX idx_trace_id trace_id TYPE bloom_filter GRANULARITY 1,
        INDEX idx_duration duration TYPE minmax GRANULARITY 1
    ) ENGINE = ReplacingMergeTree
PARTITION BY toDate(start_time)
ORDER BY (service_name, name, toDateTime(start_time), trace_id, id, span_hash)
