// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package types

// ReadSkillInput defines the input parameters for the read_skill MCP tool.
type ReadSkillInput struct {
	Path string `json:"path" jsonschema:"Relative path within the skills directory (e.g. SKILL.md or detect-n-plus-one/SKILL.md)."`
}

// ReadSkillOutput defines the output of the read_skill MCP tool. The skill body
// is not here: it travels in the result's content block as unescaped markdown.
// The SDK marshals this struct into StructuredContent, so a body in both places
// would go out twice.
type ReadSkillOutput struct {
	// Truncated reports that the file exceeded the server's max_read_file_size
	// and the content block holds only its leading bytes.
	Truncated bool `json:"truncated"`
}
