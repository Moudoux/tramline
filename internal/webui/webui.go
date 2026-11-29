// Package webui holds the browser files: the read-only page the server shows, the GUI
// that tramline gui and the web GUI show, and what they share, such as the 3D view.
package webui

import (
	"embed"
	"io/fs"
)

//go:embed page shared gui auth
var files embed.FS

// Page is the read-only page served by the Pi.
func Page() fs.FS { return sub("page") }

// GUI is the full GUI, which tramline gui serves on this machine and the web GUI on the Pi.
func GUI() fs.FS { return sub("gui") }

// Auth is the web GUI's sign-in pages' style and icon, which need no sign-in.
func Auth() fs.FS { return sub("auth") }

// Shared is what both use, served under /shared/.
func Shared() fs.FS { return sub("shared") }

func sub(dir string) fs.FS {
	out, err := fs.Sub(files, dir)
	if err != nil {
		panic(err)
	}
	return out
}
