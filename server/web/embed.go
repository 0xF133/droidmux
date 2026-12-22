package web

import "embed"

// FS contains the built Svelte assets under dist/.
//
//go:embed dist
var FS embed.FS
