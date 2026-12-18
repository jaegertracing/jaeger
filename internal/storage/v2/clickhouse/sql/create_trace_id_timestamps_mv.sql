CREATE MATERIALIZED VIEW IF NOT EXISTS trace_id_timestamps_mv
TO trace_id_timestamps{{ .LocalTableSuffix }}
AS
SELECT
    trace_id,
    min(start_time) AS start,
    max(fromUnixTimestamp64Nano(toUnixTimestamp64Nano(start_time) + if(duration > toInt64(9223372036854775807) - toUnixTimestamp64Nano(start_time), 0, duration))) AS end
FROM spans{{ .LocalTableSuffix }}
GROUP BY trace_id;
