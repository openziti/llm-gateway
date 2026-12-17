// Package ui is the client's page, built by npm into dist and embedded.
package ui

import (
	"io/fs"
	"net/http"
	"path"
	"strings"

	"github.com/openziti/llm-gateway/providers"
)

// Handler serves the page: its files by name, and its index for every other
// path. a binary built with no_ui has no page, and says so.
func Handler() http.Handler {
	dist, err := fs.Sub(bundle, "dist")
	if err != nil {
		panic(err) // only for a path that is not valid
	}
	return newHandler(dist)
}

func newHandler(dist fs.FS) http.Handler {
	files := http.FileServerFS(dist)
	index, indexErr := fs.ReadFile(dist, "index.html")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if path.Ext(name) != "" && name != "index.html" {
			if _, err := fs.Stat(dist, name); err != nil {
				providers.HandleNotFound(w, r)
				return
			}
			files.ServeHTTP(w, r)
			return
		}
		if indexErr != nil {
			providers.WriteError(w, providers.NewAPIError("this build has no page", providers.ErrorTypeNotFound), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(index)
	})
}
