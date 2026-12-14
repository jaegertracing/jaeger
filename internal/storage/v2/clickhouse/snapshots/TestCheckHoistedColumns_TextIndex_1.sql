-- non-Distributed table, index with the tokenizer of the condition
no error

-- non-Distributed table, index is missing
text index of the hoisted attribute column "gen_ai_prompt" is missing; add it with: ALTER TABLE spans ADD INDEX idx_gen_ai_prompt_text lower(`gen_ai_prompt`) TYPE text(tokenizer = 'splitByNonAlpha')

-- non-Distributed table, index with another tokenizer
text index of the hoisted attribute column "gen_ai_prompt" does not match its configuration: the spans table declares it with the tokenizer [splitByString], and the configuration needs [splitByNonAlpha]; a changed text index needs a schema migration

-- non-Distributed table, index with a preprocessor
text index of the hoisted attribute column "gen_ai_prompt" does not match its configuration: the spans table declares it with the arguments [preprocessor], and the configuration needs an index with neither a preprocessor nor a postprocessor; a changed text index needs a schema migration

-- non-Distributed table, index with a postprocessor
text index of the hoisted attribute column "gen_ai_prompt" does not match its configuration: the spans table declares it with the arguments [postprocessor], and the configuration needs an index with neither a preprocessor nor a postprocessor; a changed text index needs a schema migration

-- non-Distributed table, index with a preprocessor and a postprocessor
text index of the hoisted attribute column "gen_ai_prompt" does not match its configuration: the spans table declares it with the arguments [preprocessor, postprocessor], and the configuration needs an index with neither a preprocessor nor a postprocessor; a changed text index needs a schema migration

-- non-Distributed table, column and index are missing
hoisted attribute column "gen_ai_prompt" is missing; add it with: ALTER TABLE spans ADD COLUMN `gen_ai_prompt` Nullable(String) MATERIALIZED if(has(str_attributes.key, 'gen_ai.prompt'), str_attributes.value[indexOf(str_attributes.key, 'gen_ai.prompt')], NULL) CODEC(ZSTD(1))
text index of the hoisted attribute column "gen_ai_prompt" is missing; add it with: ALTER TABLE spans ADD INDEX idx_gen_ai_prompt_text lower(`gen_ai_prompt`) TYPE text(tokenizer = 'splitByNonAlpha')

-- non-Distributed table, another codec and index with another tokenizer
hoisted attribute column "gen_ai_prompt" does not match its configuration: the spans table declares it as [Nullable(String) MATERIALIZED if(has(str_attributes.key, 'gen_ai.prompt'), str_attributes.value[indexOf(str_attributes.key, 'gen_ai.prompt')], NULL) CODEC(ZSTD(3))], and the configuration needs [Nullable(String) MATERIALIZED if(has(str_attributes.key, 'gen_ai.prompt'), str_attributes.value[indexOf(str_attributes.key, 'gen_ai.prompt')], NULL) CODEC(ZSTD(1))]; a changed hoisted attribute needs a schema migration
text index of the hoisted attribute column "gen_ai_prompt" does not match its configuration: the spans table declares it with the tokenizer [ngrams], and the configuration needs [splitByNonAlpha]; a changed text index needs a schema migration

-- Distributed table, the storage table has the index
no error

-- Distributed table, the storage table has no index
text index of the hoisted attribute column "gen_ai_prompt" is missing; add it with: ALTER TABLE spans_local ADD INDEX idx_gen_ai_prompt_text lower(`gen_ai_prompt`) TYPE text(tokenizer = 'splitByNonAlpha')

-- Distributed table, the storage table has an index with another tokenizer
text index of the hoisted attribute column "gen_ai_prompt" does not match its configuration: the spans_local table declares it with the tokenizer [splitByString], and the configuration needs [splitByNonAlpha]; a changed text index needs a schema migration

-- Distributed table, columns and index are missing
hoisted attribute column "gen_ai_prompt" is missing; add it with: ALTER TABLE spans_local ADD COLUMN `gen_ai_prompt` Nullable(String) MATERIALIZED if(has(str_attributes.key, 'gen_ai.prompt'), str_attributes.value[indexOf(str_attributes.key, 'gen_ai.prompt')], NULL) CODEC(ZSTD(1)); ALTER TABLE spans ADD COLUMN `gen_ai_prompt` Nullable(String) MATERIALIZED if(has(str_attributes.key, 'gen_ai.prompt'), str_attributes.value[indexOf(str_attributes.key, 'gen_ai.prompt')], NULL) CODEC(ZSTD(1))
text index of the hoisted attribute column "gen_ai_prompt" is missing; add it with: ALTER TABLE spans_local ADD INDEX idx_gen_ai_prompt_text lower(`gen_ai_prompt`) TYPE text(tokenizer = 'splitByNonAlpha')

-- Distributed table without a spans_local table, index is not checked
no error

-- index lookup fails
failed to read the text index of the hoisted attribute column "gen_ai_prompt" of the spans table: assert.AnError general error for testing

-- index lookup scan fails
failed to read the text index of the hoisted attribute column "gen_ai_prompt" of the spans table: assert.AnError general error for testing

-- index lookup rows fail
failed to read the text index of the hoisted attribute column "gen_ai_prompt" of the spans table: assert.AnError general error for testing
