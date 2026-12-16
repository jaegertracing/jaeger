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
        bool_attributes Nested (key String, value Bool),
        double_attributes Nested (key String, value Float64),
        int_attributes Nested (key String, value Int64),
        str_attributes Nested (key String, value String),
        complex_attributes Nested (key String, value String),
        events Nested (
            name String,
            timestamp DateTime64 (9),
            bool_attributes Nested (key String, value Bool),
            double_attributes Nested (key String, value Float64),
            int_attributes Nested (key String, value Int64),
            str_attributes Nested (key String, value String),
            complex_attributes Nested (key String, value String)
        ),
        links Nested (
            trace_id String,
            span_id String,
            trace_state String,
            bool_attributes Nested (key String, value Bool),
            double_attributes Nested (key String, value Float64),
            int_attributes Nested (key String, value Int64),
            str_attributes Nested (key String, value String),
            complex_attributes Nested (key String, value String)
        ),
        service_name String,
        resource_bool_attributes Nested (key String, value Bool),
        resource_double_attributes Nested (key String, value Float64),
        resource_int_attributes Nested (key String, value Int64),
        resource_str_attributes Nested (key String, value String),
        resource_complex_attributes Nested (key String, value String),
        scope_name String,
        scope_version String,
        scope_bool_attributes Nested (key String, value Bool),
        scope_double_attributes Nested (key String, value Float64),
        scope_int_attributes Nested (key String, value Int64),
        scope_str_attributes Nested (key String, value String),
        scope_complex_attributes Nested (key String, value String),
        -- span_hash hashes the content of the span. It is part of the sort key so that
        -- ReplacingMergeTree collapses the rows of a retried write that carry the same
        -- span, while two spans that share a span ID but differ in content are kept apart.
        -- The default is unique per row, so a writer of an earlier version, which does not
        -- send the column, never makes two of its spans collapse into one.
        span_hash FixedString(16) DEFAULT reinterpretAsFixedString(generateUUIDv4()),
        `gen_ai_prompt` Nullable(String) MATERIALIZED if(has(str_attributes.key, 'gen_ai.prompt'), str_attributes.value[indexOf(str_attributes.key, 'gen_ai.prompt')], NULL) CODEC(ZSTD(1)),
        INDEX idx_gen_ai_prompt_text lower(`gen_ai_prompt`) TYPE text(tokenizer = 'splitByNonAlpha'),
        `gen_ai_request_model` Nullable(String) MATERIALIZED if(has(str_attributes.key, 'gen_ai.request.model'), str_attributes.value[indexOf(str_attributes.key, 'gen_ai.request.model')], NULL) CODEC(ZSTD(1)),
        `index` Nullable(String) MATERIALIZED if(has(resource_str_attributes.key, 'note'), resource_str_attributes.value[indexOf(resource_str_attributes.key, 'note')], NULL) CODEC(ZSTD(1)),
        INDEX idx_index_text lower(`index`) TYPE text(tokenizer = 'splitByNonAlpha'),
        INDEX idx_trace_id trace_id TYPE bloom_filter GRANULARITY 1,
        INDEX idx_duration duration TYPE minmax GRANULARITY 1
    ) ENGINE = ReplacingMergeTree
PARTITION BY toDate(start_time)
ORDER BY (service_name, name, toDateTime(start_time), trace_id, id, span_hash)
