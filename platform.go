package main

import (
	"bytes"
	"embed"
	"io/fs"
	"net/http"
)

// Only the platform assets are embedded here. The original console continues
// to come from the service's own static/index.html, including local updates.
//go:embed platform_web
var platformWeb embed.FS

func mountPlatform(mux *http.ServeMux, addr string, console []byte, html func([]byte) http.HandlerFunc, api *API) {
	if addr != ":6035" {
		mux.HandleFunc("/{$}", html(console))
		return
	}
	files, err := fs.Sub(platformWeb, "platform_web")
	if err != nil {
		panic(err)
	}
	home, err := fs.ReadFile(files, "index.html")
	if err != nil {
		panic(err)
	}
	mux.HandleFunc("/{$}", html(home))
	console = bytes.Replace(console, []byte("<body>"),
		[]byte(`<body><a href="/" style="display:inline-block;margin-bottom:12px;color:#9db9ff">← Genlyn Platform</a>`), 1)
	mux.HandleFunc("/eviyos/{$}", html(console))
	mux.HandleFunc("GET /api/hdmi/devices", api.hdmiDevices)
	mux.HandleFunc("POST /api/hdmi/bind", api.hdmiBind)
	mux.HandleFunc("POST /api/hdmi/devices/{id}/cmd", api.hdmiCommand)
	mux.Handle("/projector/", projectorProxy("http://prod.genlyn.com:6080"))
	server := http.FileServer(http.FS(files))
	mux.HandleFunc("/devices/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		server.ServeHTTP(w, r)
	})
}
