// Package web embeds the built React dashboard assets.
package web

import "embed"

// Dist holds the production Vite build output (web/dist).
//
//go:embed all:dist
var Dist embed.FS
