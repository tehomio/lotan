// Package hubui is the shachar-server dashboard: a Vite + React + TypeScript
// single-page app in web/, built into the gitignored dist/ and embedded here.
//
// The bundle is generated, never committed. `mise run go:generate` (go
// generate ./...) runs web/build.sh, which installs the pinned npm
// dependencies (npm ci, only when the lockfile changed) and builds the bundle,
// so Node must be on PATH. A bare `go build` in a fresh checkout fails at
// compile on the missing embed and is unsupported, as with internal/payload.
// The vitest suite runs through `mise run hubui:test`.
package hubui

import (
	"embed"
	"io/fs"
)

//go:generate bash web/build.sh

//go:embed all:dist
var dist embed.FS

// FS returns the built dashboard rooted at its index.html.
func FS() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // "dist" is a valid, constant path
	}
	return sub
}
