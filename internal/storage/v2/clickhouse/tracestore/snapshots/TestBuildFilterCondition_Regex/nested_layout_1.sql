-- a pattern on the span name
-- binds [^GET /cart]
s.name REGEXP ?
-- a pattern with a dot clears the flag that lets the dot match a newline
-- binds [(?-s)^GET /c.rt]
s.name REGEXP ?
-- a pattern whose dot matches a newline is sent as written
-- binds [(?s)^GET.*cart]
s.name REGEXP ?
-- a pattern that is a typed string
-- binds [^GET /cart]
s.name REGEXP ?
-- a pattern on a field that a span can lack
-- binds [(?-s)time.?out]
(s.status_message != '' AND s.status_message REGEXP ?)
-- a pattern on the span kind matches the word, not the stored value
-- binds [ server]
s.kind IN (?, ?)
-- a pattern on the span kind that matches no word is false
-- binds []
false
-- a pattern on the span status matches the word, not the stored value
-- binds [Unset Error]
s.status_code IN (?, ?)
-- a pattern on the name of an event
-- binds [^cache]
arrayExists(x -> x.name REGEXP ?, s.events)
-- a pattern on the trace state of a link, which a link can lack
-- binds [^congo=]
arrayExists(x -> x.trace_state != '' AND x.trace_state REGEXP ?, s.links)
-- a pattern on a span attribute
-- binds [http.route ^/api/]
(
	arrayExists((key, value) -> key = ? AND value REGEXP ?, s.str_attributes.key, s.str_attributes.value)
)
-- a pattern on an unqualified attribute searches the span and the resource
-- binds [zone ^us- zone ^us-]
(
	arrayExists((key, value) -> key = ? AND value REGEXP ?, s.str_attributes.key, s.str_attributes.value)
	OR
	arrayExists((key, value) -> key = ? AND value REGEXP ?, s.resource_str_attributes.key, s.resource_str_attributes.value)
)
-- a pattern on a scope attribute
-- binds [library.language ^go]
(
	arrayExists((key, value) -> key = ? AND value REGEXP ?, s.scope_str_attributes.key, s.scope_str_attributes.value)
)
-- a pattern on a link attribute
-- binds [zone ^us-]
(
	arrayExists(x -> arrayExists((key, value) -> key = ? AND value REGEXP ?, x.str_attributes.key, x.str_attributes.value), s.links)
)
-- a pattern on an event attribute
-- binds [exception.type Error$]
(
	arrayExists(x -> arrayExists((key, value) -> key = ? AND value REGEXP ?, x.str_attributes.key, x.str_attributes.value), s.events)
)
