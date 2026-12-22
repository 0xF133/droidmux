// Package webui serves the embedded Svelte frontend.
package webui

import (
	"io/fs"
	"net/http"

	"droidmux/server/web"
)

// Handler serves the embedded Svelte build from server/web/dist.
func Handler() http.Handler {
	sub, err := fs.Sub(web.FS, "dist")
	if err != nil {
		panic(err)
	}
	return http.FileServer(http.FS(sub))
}
