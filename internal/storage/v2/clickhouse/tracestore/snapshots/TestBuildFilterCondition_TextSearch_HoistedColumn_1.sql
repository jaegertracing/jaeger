-- words in a hoisted attribute
-- binds [[claude]]
(
	(s.`model_column` IS NOT NULL AND hasAllTokens(lower(s.`model_column`), ?))
)
-- a phrase in a hoisted attribute
-- binds [[claude fable]]
(
	(s.`model_column` IS NOT NULL AND hasSubstr(tokens(lower(assumeNotNull(s.`model_column`))), ?))
)
-- words in a hoisted attribute that has a text index
-- binds [[refund policy]]
(
	(s.`prompt_column` IS NOT NULL AND hasAllTokens(lower(s.`prompt_column`), ?))
)
-- a phrase in a hoisted attribute that has a text index
-- binds [[refund policy] [refund policy]]
(
	(s.`prompt_column` IS NOT NULL AND hasAllTokens(lower(s.`prompt_column`), ?) AND hasSubstr(tokens(lower(assumeNotNull(s.`prompt_column`))), ?))
)
-- a negated phrase in a hoisted attribute that has a text index
-- binds [[refund policy] [refund policy]]
NOT (
	(
		(s.`prompt_column` IS NOT NULL AND hasAllTokens(lower(s.`prompt_column`), ?) AND hasSubstr(tokens(lower(assumeNotNull(s.`prompt_column`))), ?))
	)
)
-- a phrase in an attribute with no level, hoisted with a text index at the span level only
-- binds [[refund policy] [refund policy] prompt [refund policy]]
(
	(s.`prompt_column` IS NOT NULL AND hasAllTokens(lower(s.`prompt_column`), ?) AND hasSubstr(tokens(lower(assumeNotNull(s.`prompt_column`))), ?))
	OR
	arrayExists((key, value) -> key = ? AND hasSubstr(tokens(lower(assumeNotNull(value))), ?), s.resource_str_attributes.key, s.resource_str_attributes.value)
)
