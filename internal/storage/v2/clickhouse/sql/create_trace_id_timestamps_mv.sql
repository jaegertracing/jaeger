CREATE MATERIALIZED VIEW IF NOT EXISTS trace_id_timestamps_mv
TO trace_id_timestamps{{ .LocalTableSuffix }}
AS
SELECT
    trace_id,
    min(start_time) AS start,
    max(fromUnixTimestamp64Nano(toUnixTimestamp64Nano(start_time) + if(duration < 0 OR toUnixTimestamp64Nano(start_time) > toInt64(9223372036854775807) - duration{{ if gt .TTLSeconds 0 }} - toInt64({{ .TTLSeconds }}) * toInt64(1000000000){{ end }}, 0, duration))) AS end
FROM spans{{ .LocalTableSuffix }}
GROUP BY trace_id;
