// Package prox provides the agent skill shipped with the CLI.
package prox

import "embed"

// Skills shares the repository's skill tree with the offline installer.
//
//go:embed skills/prox
var Skills embed.FS
