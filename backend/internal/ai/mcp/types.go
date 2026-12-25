// Package mcp handles operator-approved remote reads. It never launches servers.
package mcp

import mcpschema "github.com/kubecenter/kubecenter/internal/ai/mcp/schema"

const Protocol = mcpschema.Protocol

type (
	Review   = mcpschema.Review
	Tool     = mcpschema.Tool
	Scope    = mcpschema.Scope
	Evidence = mcpschema.Evidence
	Store    = mcpschema.Store
)
