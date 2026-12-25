INDEX idx_gen_ai_prompt_text lower(`gen_ai_prompt`) TYPE text(tokenizer = 'splitByNonAlpha'),
INDEX idx_index_text lower(`index`) TYPE text(tokenizer = 'splitByNonAlpha')
