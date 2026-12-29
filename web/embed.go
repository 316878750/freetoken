// Package web exposes the embedded web console served by the control plane.
// The console is a dependency-free single-page app in dist/index.html. When no
// build is present (web/dist/index.html missing), Dist returns nil and the
// console falls back to a JSON landing response.
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var distFS embed.FS

// Dist returns the built console files, or nil when no build is embedded.
func Dist() fs.FS {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		return nil
	}
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		return nil
	}
	return sub
}
