package player

import (
	"embed"
	"fmt"
	"io/fs"
	"net/http"
)

//go:embed web/*
var webFS embed.FS

func (h *handler) registerWeb(mux *http.ServeMux) {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(fmt.Errorf("player web fs: %w", err))
	}
	indexHTML, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		panic(fmt.Errorf("player web index.html: %w", err))
	}

	serveIndex := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(indexHTML)
	}

	mux.HandleFunc("GET /watch", serveIndex)
	mux.HandleFunc("GET /watch/{$}", serveIndex)
	mux.Handle("GET /watch/assets/", http.StripPrefix("/watch/assets/", http.FileServerFS(sub)))
}
