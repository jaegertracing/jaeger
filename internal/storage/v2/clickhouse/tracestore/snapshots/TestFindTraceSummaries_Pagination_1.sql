SELECT max(s.start_time), s.trace_id
FROM spans s
WHERE 1=1
	AND s.service_name = ?
	AND s.start_time >= ?
	AND s.start_time <= ?
GROUP BY s.trace_id
ORDER BY max(s.start_time) DESC, s.trace_id ASC
LIMIT ?
