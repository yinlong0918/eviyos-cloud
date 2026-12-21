package main

import (
	"embed"
	"flag"
	"io/fs"
	"log"
	"net/http"
	"path/filepath"
	"strings"
)

//go:embed static
var staticFS embed.FS

func main() {
	addr := flag.String("addr", ":6030", "listen address")
	dbPath := flag.String("db", "eviyos.db", "sqlite database path")
	vidDir := flag.String("videos", "videos", "video library directory (videos.json + *.bin)")
	firmwareDir := flag.String("firmwares", "", "persistent binary firmware directory")
	otaBase := flag.String("ota-public-base", "https://de.genlyn.com", "HTTPS device download base")
	features134 := flag.Bool("features-134", false, "enable media download and batch OTA after test rollout")
	flag.Parse()
	if *addr == ":6035" && *otaBase == "https://de.genlyn.com" {
		*otaBase = "https://de.genlyn.com/test"
	}

	store, err := OpenStore(*dbPath)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	hub := NewHub(store)
	if *firmwareDir == "" {
		*firmwareDir = filepath.Join(filepath.Dir(*dbPath), "firmwares")
	}
	ota, err := NewOTAService(store, *firmwareDir, *otaBase, "http://127.0.0.1:8084")
	if err != nil {
		log.Fatalf("OTA setup: %v", err)
	}
	hub.ota = ota
	ota.hub = hub

	sub, _ := fs.Sub(staticFS, "static")
	api := &API{ota: ota, hub: hub, store: store, fwFS: sub, vidDir: *vidDir}

	syncPlay, err := NewSyncService(store, hub)
	if err != nil {
		log.Fatalf("sync setup: %v", err)
	}
	api.syncPlay = syncPlay
	media, err := NewMediaService(store, hub, *vidDir, filepath.Join(filepath.Dir(*dbPath), "media"), *otaBase)
	if err != nil {
		log.Fatalf("media setup: %v", err)
	}
	enabled134 := *features134 || *addr == ":6035"
	if enabled134 {
		api.media = media
		hub.media = media
	}
	if err := StartMQTT(hub, *addr); err != nil {
		log.Fatalf("MQTT configuration: %v", err)
	}
	if *addr == ":6035" {
		sim, err := NewSimOTAService(store, hub)
		if err != nil {
			log.Fatalf("sim OTA setup: %v", err)
		}
		api.simOTA = sim
		hub.simOTA = sim
	}
	mux := http.NewServeMux()
	if enabled134 {
		mux.HandleFunc("/media/bin/", media.download)
		mux.HandleFunc("/api/eviyos/ota/batches", api.handleOTABatches)
		mux.HandleFunc("/api/eviyos/ota/batches/", api.handleOTABatches)
	}
	mux.HandleFunc("/api/eviyos/sync-play", api.handleSyncPlay)
	mux.HandleFunc("/api/eviyos/sync-play/", api.handleSyncPlay)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/eviyos/ota/overview", api.handleOTAOverview)
	mux.HandleFunc("/api/eviyos/ota/firmwares", api.handleOTAFirmwares)
	mux.HandleFunc("/api/eviyos/ota/firmwares/", api.handleOTAFirmwareItem)
	mux.HandleFunc("/ota/latest", ota.latest)
	mux.HandleFunc("/ota/upgrade/report", ota.report)
	mux.HandleFunc("/ota/firmware/", ota.download)
	// device channel
	mux.HandleFunc("/ws/device", hub.ServeDeviceWS)
	if *addr == ":6035" {
		registerLive(mux, hub)
	}

	// user REST
	mux.HandleFunc("/api/eviyos/auth/register", api.handleAuth("register"))
	mux.HandleFunc("/api/eviyos/auth/login", api.handleAuth("login"))
	mux.HandleFunc("/api/eviyos/bind", api.handleBind)
	mux.HandleFunc("/api/eviyos/unbind", api.handleBind)
	mux.HandleFunc("/api/eviyos/pending-binds", api.handlePendingBinds)
	mux.HandleFunc("/api/eviyos/devices", api.handleDevices)
	mux.HandleFunc("/api/eviyos/all-devices", api.handleAllDevices)
	mux.HandleFunc("/api/eviyos/registry", api.handleRegistry)
	mux.HandleFunc("/api/eviyos/devices/", api.handleDeviceAction)
	mux.HandleFunc("/api/eviyos/firmwares", api.handleFirmwares)
	mux.HandleFunc("/api/eviyos/videos", api.handleVideos)
	mux.HandleFunc("/api/eviyos/videos/upload", api.handleVideoUpload)

	// video library files (live-stream source for the console)
	mux.Handle("/videos/", http.StripPrefix("/videos/", http.FileServer(http.Dir(*vidDir))))

	// static console + hardware simulator
	indexHTML, _ := fs.ReadFile(sub, "index.html")
	if !enabled134 {
		indexHTML = []byte(strings.Replace(string(indexHTML), "<body>", "<body data-features-134=\"disabled\">", 1))
	}
	simHTML, _ := fs.ReadFile(sub, "sim.html")
	fileServer := http.FileServer(http.FS(sub))
	serveHTML := func(b []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Write(b)
		}
	}
	mountPlatform(mux, *addr, indexHTML, serveHTML, api)
	mux.HandleFunc("/sim", serveHTML(simHTML))
	mux.Handle("/", fileServer)

	log.Printf("eviyos-cloud listening on %s (db=%s)", *addr, *dbPath)
	log.Fatal(http.ListenAndServe(*addr, mux))
}
