// Package docs carries the guide for agents, so the binary prints the same file the repository shows.
package docs

import _ "embed"

// Skill is docs/SKILL.md, the guide for agents.
//
// WO-476: the binary prints this file.
//
//go:embed SKILL.md
var Skill string
