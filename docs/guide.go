// Package docs embeds the documentation shipped with graft.
package docs

import _ "embed"

// AgentGuide is the text printed by graft guide.
//
//go:embed agents.md
var AgentGuide string
