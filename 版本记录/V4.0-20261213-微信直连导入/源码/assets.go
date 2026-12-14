package main

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed web/index.html web/echarts.min.js web/lucide.min.js web/screen.js web/scroll.js
var embeddedWeb embed.FS

func webAssets() http.FileSystem {
	root, err := fs.Sub(embeddedWeb, "web")
	if err != nil {
		panic(err)
	}
	return http.FS(root)
}
