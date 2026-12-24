SELECT
    max(s.start_time),
    s.trace_id
FROM spans s
WHERE 1=1
	AND s.service_name = ?
	AND s.start_time >= fromUnixTimestamp64Nano(?)
	AND s.start_time <= fromUnixTimestamp64Nano(?)
GROUP BY s.trace_id
HAVING (max(s.start_time) < fromUnixTimestamp64Nano(?) OR (max(s.start_time) = fromUnixTimestamp64Nano(?) AND s.trace_id > ?))
ORDER BY max(s.start_time) DESC, s.trace_id ASC
LIMIT ?
