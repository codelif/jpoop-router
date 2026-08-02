// Package ui carries the compiled dashboard.
//
// The built assets are embedded in the binary rather than installed as loose
// files. That keeps deployment to a single artefact, makes the bundle and the
// server that serves it impossible to get out of step, and means the console
// process needs no read access to anything on disk beyond its TLS material.
package ui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var dist embed.FS

// Assets returns the dashboard's files rooted at dist.
func Assets() (fs.FS, error) {
	return fs.Sub(dist, "dist")
}
