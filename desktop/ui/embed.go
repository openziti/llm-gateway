//go:build !no_ui

package ui

import "embed"

//go:embed all:dist
var bundle embed.FS
