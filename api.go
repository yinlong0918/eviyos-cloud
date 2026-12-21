package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

type API struct {
	simOTA   *SimOTAService
	media    *MediaService
	syncPlay *SyncService
	ota      *OTAService
	hub      *Hub
	store    *Store
	fwFS     fs.FS  // embedded static/, contains fw/<ver>.json manifests
	vidDir   string // on-disk video library: <name>.bin frames + videos.json
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": msg})
}

func (a *API) auth(r *http.Request) (int64, string, bool) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if tok == "" {
		return 0, "", false
	}
	uid, ok := a.store.SessionUser(tok)
	if !ok {
		return 0, "", false
	}
	var name string
	a.store.db.QueryRow(`SELECT username FROM users WHERE id=?`, uid).Scan(&name)
	return uid, name, true
}

// POST /api/eviyos/auth/register {username,password}
// POST /api/eviyos/auth/login    {username,password}
func (a *API) handleAuth(mode string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.Username == "" || in.Password == "" {
			writeErr(w, 400, "username/password required")
			return
		}
		if mode == "register" {
			hash, err := bcrypt.GenerateFromPassword([]byte(in.Password), bcrypt.DefaultCost)
			if err != nil {
				writeErr(w, 500, "hash failed")
				return
			}
			if _, err := a.store.CreateUser(in.Username, string(hash)); err != nil {
				writeErr(w, 409, "username taken")
				return
			}
		}
		uid, hash, err := a.store.UserByName(in.Username)
		if err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(in.Password)) != nil {
			writeErr(w, 401, "invalid credentials")
			return
		}
		b := make([]byte, 24)
		rand.Read(b)
		tok := strings.ToLower(hexEncode(b))
		a.store.CreateSession(tok, uid, 7*24*time.Hour)
		writeJSON(w, 200, map[string]any{"ok": true, "token": tok, "username": in.Username})
	}
}

func hexEncode(b []byte) string {
	const hexdig = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, c := range b {
		out[i*2], out[i*2+1] = hexdig[c>>4], hexdig[c&15]
	}
	return string(out)
}

// POST /api/eviyos/bind {code}        (user JWT)
// POST /api/eviyos/unbind {device_id} (user JWT)
func (a *API) handleBind(w http.ResponseWriter, r *http.Request) {
	uid, user, ok := a.auth(r)
	if !ok {
		writeErr(w, 401, "auth required")
		return
	}
	var in struct {
		Code     string `json:"code"`
		DeviceID string `json:"device_id"`
	}
	json.NewDecoder(r.Body).Decode(&in)
	if strings.HasSuffix(r.URL.Path, "unbind") {
		if in.DeviceID == "" {
			writeErr(w, 400, "device_id required")
			return
		}
		a.store.Unbind(uid, in.DeviceID)
		a.hub.NotifyBound(in.DeviceID, user, a.store.DeviceBound(in.DeviceID))
		a.store.LogEvent(in.DeviceID, "unbind", `{"user":"`+user+`"}`)
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	if in.Code == "" && in.DeviceID == "" {
		writeErr(w, 400, "code or device_id required")
		return
	}
	var deviceID string
	if in.DeviceID != "" {
		// claim by serial number: dev convenience — prod may want to
		// require the code (physical-possession proof) or restrict to unbound.
		if !a.store.DeviceExists(in.DeviceID) {
			writeErr(w, 404, "device not registered")
			return
		}
		deviceID = in.DeviceID
	} else {
		var valid bool
		deviceID, valid = a.store.ConsumeBindCode(in.Code)
		if !valid {
			writeErr(w, 400, "invalid or expired code")
			return
		}
	}
	a.store.Bind(uid, deviceID)
	a.hub.NotifyBound(deviceID, user, true)
	a.store.LogEvent(deviceID, "bind", `{"user":"`+user+`"}`)
	writeJSON(w, 200, map[string]any{"ok": true, "device_id": deviceID})
}

// GET /api/eviyos/pending-binds (user JWT) — dev debug: shows outstanding
// bind codes so testers can bind without reading the device display.
// TODO(prod): restrict to admin or remove.
func (a *API) handlePendingBinds(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := a.auth(r); !ok {
		writeErr(w, 401, "auth required")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "binds": a.store.PendingBindCodes()})
}

// GET /api/eviyos/devices (user JWT)
func (a *API) handleDevices(w http.ResponseWriter, r *http.Request) {
	uid, _, ok := a.auth(r)
	if !ok {
		writeErr(w, 401, "auth required")
		return
	}
	devs, err := a.store.UserDevices(uid)
	if err != nil {
		writeErr(w, 500, "db error")
		return
	}
	type out struct {
		DeviceMetadata
		DeviceID string  `json:"device_id"`
		FW       string  `json:"fw"`
		Online   bool    `json:"online"`
		LastSeen int64   `json:"last_seen"`
		Playing  string  `json:"playing,omitempty"`
		RSSI     int     `json:"rssi,omitempty"`
		Top      float64 `json:"top,omitempty"`
		Bot      float64 `json:"bot,omitempty"`
	}
	list := []out{}
	for _, d := range devs {
		o := out{DeviceMetadata: a.hub.Metadata(d.DeviceID), DeviceID: d.DeviceID, FW: d.FW, LastSeen: d.LastSeen, Online: a.hub.Online(d.DeviceID)}
		if _, _, hb, online := a.hub.Live(d.DeviceID); online && hb != nil {
			o.Playing, o.RSSI, o.Top, o.Bot = hb.Playing, hb.RSSI, hb.Top, hb.Bot
		}
		list = append(list, o)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "devices": list})
}

// GET /api/eviyos/all-devices (user JWT) — dev debug: every registered device,
// bound or not, so test/sample devices never get lost from the UI.
// TODO(prod): restrict to admin.
func (a *API) handleAllDevices(w http.ResponseWriter, r *http.Request) {
	uid, _, ok := a.auth(r)
	if !ok {
		writeErr(w, 401, "auth required")
		return
	}
	devs, err := a.store.AllDevices()
	if err != nil {
		writeErr(w, 500, "db error")
		return
	}
	type out struct {
		DeviceMetadata
		DeviceID string `json:"device_id"`
		FW       string `json:"fw"`
		Online   bool   `json:"online"`
		BoundMe  bool   `json:"bound_me"`
		BoundAny bool   `json:"bound_any"`
		LastSeen int64  `json:"last_seen"`
	}
	list := []out{}
	for _, d := range devs {
		list = append(list, out{
			DeviceMetadata: a.hub.Metadata(d.DeviceID),
			DeviceID:       d.DeviceID, FW: d.FW, LastSeen: d.LastSeen,
			Online:   a.hub.Online(d.DeviceID),
			BoundMe:  a.store.IsBound(uid, d.DeviceID),
			BoundAny: a.store.DeviceBound(d.DeviceID),
		})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "devices": list})
}

// GET /api/eviyos/registry — PUBLIC, dev only: registered device_ids + online
// flag so the sim page can re-add sample devices. No secrets exposed.
// TODO(prod): remove or require admin.
func (a *API) handleRegistry(w http.ResponseWriter, r *http.Request) {
	devs, err := a.store.AllDevices()
	if err != nil {
		writeErr(w, 500, "db error")
		return
	}
	list := []map[string]any{}
	for _, d := range devs {
		list = append(list, map[string]any{
			"device_id": d.DeviceID, "fw": d.FW,
			"online": a.hub.Online(d.DeviceID), "bound": a.store.DeviceBound(d.DeviceID),
		})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "devices": list})
}

// POST /api/eviyos/devices/{id}/cmd   {cmd, arg}
// POST /api/eviyos/devices/{id}/draw  {ops:[...]}
// POST /api/eviyos/devices/{id}/frame (raw 25600B body)
// GET  /api/eviyos/devices/{id}/events
func (a *API) handleDeviceAction(w http.ResponseWriter, r *http.Request) {
	uid, _, ok := a.auth(r)
	if !ok {
		writeErr(w, 401, "auth required")
		return
	}
	// path: /api/eviyos/devices/{id}/{action}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/eviyos/devices/"), "/")
	if len(parts) != 2 || parts[0] == "" {
		writeErr(w, 404, "bad path")
		return
	}
	deviceID, action := parts[0], parts[1]
	if !a.store.IsBound(uid, deviceID) {
		writeErr(w, 403, "device not bound to this user")
		return
	}
	if a.hub.Metadata(deviceID).Transport == "mqtt" && (action == "draw" || action == "frame" || action == "ota" || action == "video" || action == "keystone") {
		writeErr(w, 422, "unsupported by physical firmware; use cmd ota_check for HTTPS binary OTA")
		return
	}
	if action == "wifi-profiles" {
		a.handleWifiProfiles(w, r, deviceID, uid)
		return
	}
	if action == "media-download" || action == "media-cancel" {
		a.handleMediaDownload(w, r, deviceID, action)
		return
	}
	if action == "ota-task" || action == "ota-tasks" || action == "ota-cancel" {
		a.handleDeviceOTA(w, r, deviceID, action)
		return
	}
	switch action {
	case "cmd":
		var in struct {
			Cmd string `json:"cmd"`
			Arg string `json:"arg"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.Cmd == "" {
			writeErr(w, 400, "cmd required")
			return
		}
		rsp, err := a.hub.SendCmd(deviceID, in.Cmd, in.Arg)
		if err != nil {
			a.store.LogCmd(deviceID, uid, in.Cmd, in.Arg, false, err.Error())
			writeErr(w, 502, err.Error())
			return
		}
		a.store.LogCmd(deviceID, uid, in.Cmd, in.Arg, rsp.OK, rsp.Out)
		writeJSON(w, 200, map[string]any{"ok": rsp.OK, "out": rsp.Out, "task_id": rsp.ID})
	case "draw":
		var in struct {
			Ops []DrawOp `json:"ops"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Ops) == 0 {
			writeErr(w, 400, "ops required")
			return
		}
		if len(in.Ops) > 512 {
			writeErr(w, 400, "too many ops")
			return
		}
		if err := a.hub.RelayDraw(deviceID, in.Ops); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "relayed": len(in.Ops)})
	case "frame":
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil || len(body) == 0 {
			writeErr(w, 400, "frame body required")
			return
		}
		if err := a.hub.RelayFrame(deviceID, body); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "bytes": len(body)})
	case "events":
		writeJSON(w, 200, map[string]any{
			"ok":         true,
			"heartbeats": a.store.RecentHeartbeats(deviceID, 10),
			"events":     a.store.RecentEvents(deviceID, 20),
		})
	case "ota":
		var in struct {
			Version string `json:"version"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.Version == "" {
			writeErr(w, 400, "version required")
			return
		}
		if _, err := fs.ReadFile(a.fwFS, "fw/"+in.Version+".json"); err != nil {
			writeErr(w, 404, "unknown firmware version")
			return
		}
		if err := a.hub.RelayOTA(deviceID, in.Version); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		a.store.LogEvent(deviceID, "ota_pushed", `{"ver":"`+in.Version+`"}`)
		writeJSON(w, 200, map[string]any{"ok": true, "version": in.Version})
	case "keystone":
		var in struct {
			KS *Keystone `json:"ks"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.KS == nil {
			writeErr(w, 400, "ks required")
			return
		}
		if err := a.hub.RelayKeystone(deviceID, in.KS); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	case "video":
		var in struct {
			Name string `json:"name"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.Name == "" {
			writeErr(w, 400, "video name required")
			return
		}
		fps, frames, err := a.loadVideo(in.Name)
		if err != nil {
			writeErr(w, 404, "video not in library")
			return
		}
		if err := a.hub.RelayVideo(deviceID, in.Name, fps, frames); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		a.store.LogEvent(deviceID, "video_pushed", `{"name":"`+in.Name+`","frames":`+strconv.Itoa(len(frames))+`}`)
		writeJSON(w, 200, map[string]any{"ok": true, "frames": len(frames)})
	case "wifi":
		// POST {aps:[{ssid,pass}]} — ordered WiFi list, device tries in sequence
		var v struct {
			APs []WifiAP `json:"aps"`
		}
		if json.NewDecoder(r.Body).Decode(&v) != nil || len(v.APs) == 0 {
			writeErr(w, 400, "aps list required")
			return
		}
		if len(v.APs) > 10 {
			writeErr(w, 400, "max 10 AP entries")
			return
		}
		for i, ap := range v.APs {
			if strings.TrimSpace(ap.SSID) == "" {
				writeErr(w, 400, fmt.Sprintf("ap #%d: empty ssid", i+1))
				return
			}
		}
		if err := a.hub.RelayWifi(deviceID, v.APs); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		a.store.LogCmd(deviceID, uid, "wifi", fmt.Sprintf("%d aps", len(v.APs)), true, "")
		writeJSON(w, 200, map[string]any{"ok": true})
	case "video-progress":
		// GET — live progress of the in-flight/last video push to this device.
		st := a.hub.PushProgress(deviceID)
		if st == nil {
			writeJSON(w, 200, map[string]any{"ok": true, "idle": true})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "name": st.Name, "sent": st.Sent, "total": st.Total, "done": st.Done, "err": st.Err})
	case "media":
		// GET — query the device's own video inventory (firmware `videos` cmd)
		// and return it structured. Works over WS (sim) and MQTT (real fw).
		rsp, err := a.hub.SendCmd(deviceID, "videos", "")
		if err != nil {
			a.store.LogCmd(deviceID, uid, "videos", "", false, err.Error())
			writeErr(w, 502, err.Error())
			return
		}
		a.store.LogCmd(deviceID, uid, "videos", "", rsp.OK, rsp.Out)
		files := parseVideoList(rsp.Out)
		if a.hub.Metadata(deviceID).Transport == "mqtt" {
			for _, f := range files {
				f["src"] = "sd"
			}
		}
		truncated := strings.Contains(rsp.Out, "output truncated")
		writeJSON(w, 200, map[string]any{"ok": rsp.OK || truncated, "complete": rsp.OK && !truncated, "truncated": truncated, "files": files, "raw": rsp.Out})
	case "video-pull":
		// POST {name} — pull a video file off the device (streams binary
		// upstream); response body IS the file (attachment download).
		var v struct {
			Name string `json:"name"`
		}
		json.NewDecoder(r.Body).Decode(&v)
		if v.Name == "" {
			writeErr(w, 400, "name required")
			return
		}
		data, fname, err := a.hub.PullVideo(r.Context(), deviceID, v.Name)
		a.store.LogCmd(deviceID, uid, "pull", v.Name, err == nil, fmt.Sprintf("%d bytes", len(data)))
		if err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="`+fname+`"`)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(data)
	case "logs":
		// GET — merged device timeline (events + commands) as readable text.
		// ?limit=N (default 500, max 5000); ?download=1 sends it as a .log attachment.
		lim := 500
		if q := r.URL.Query().Get("limit"); q != "" {
			if n, e := strconv.Atoi(q); e == nil && n > 0 {
				lim = min(n, 5000)
			}
		}
		rows := a.store.DeviceLog(deviceID, lim)
		var b strings.Builder
		dev, _ := a.store.DeviceRowByID(deviceID)
		fmt.Fprintf(&b, "# GENLYN device log   %s\n# fw=%s  last_ip=%s  last_seen=%s\n# exported %s — %d entries (events + commands, chronological)\n\n",
			deviceID, dev.FW, dev.LastIP, time.Unix(dev.LastSeen, 0).Format("2006-01-02 15:04:05"),
			time.Now().Format("2006-01-02 15:04:05"), len(rows))
		for i := len(rows) - 1; i >= 0; i-- { // rows are newest-first; print oldest→newest
			row := rows[i]
			ts := time.Unix(row["ts"].(int64), 0).Format("2006-01-02 15:04:05")
			who := ""
			if u := row["user"].(string); u != "" {
				who = "@" + u
			}
			if row["kind"] == "cmd" {
				fmt.Fprintf(&b, "%s  CMD  %-22s %-9s %-3s  %s\n", ts, row["a"], who, row["b"], cleanOut(row["c"].(string)))
			} else {
				fmt.Fprintf(&b, "%s  EVT  %-22s %-9s %s\n", ts, row["a"], who, prettyData(row["b"].(string)))
			}
		}
		if r.URL.Query().Get("download") == "1" {
			w.Header().Set("Content-Disposition", `attachment; filename="`+deviceID+`.log"`)
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, b.String())
	default:
		writeErr(w, 404, "unknown action")
	}
}

// prettyData renders an event's JSON payload as readable k=v pairs.
func prettyData(data string) string {
	data = strings.TrimSpace(data)
	if data == "" {
		return ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(data), &m) != nil {
		return data
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, m[k]))
	}
	return strings.Join(parts, " ")
}

// cleanOut flattens a device reply to a single readable line.
func cleanOut(out string) string {
	out = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(out, "\r\n", " "), "\n", " "))
	if out == "" {
		return "—"
	}
	return out
}

// GET /api/eviyos/firmwares — list embedded fw manifests
func (a *API) handleFirmwares(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := a.auth(r); !ok {
		writeErr(w, 401, "auth required")
		return
	}
	ents, _ := fs.ReadDir(a.fwFS, "fw")
	list := []map[string]any{}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := fs.ReadFile(a.fwFS, "fw/"+e.Name())
		if err != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			m["file"] = e.Name()
			list = append(list, m)
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "firmwares": list})
}

// GET /api/eviyos/videos — video library (videos.json + *.bin in vidDir)
func (a *API) handleVideos(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := a.auth(r); !ok {
		writeErr(w, 401, "auth required")
		return
	}
	raw, err := os.ReadFile(filepath.Join(a.vidDir, "videos.json"))
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": true, "videos": []any{}})
		return
	}
	var vids []map[string]any
	json.Unmarshal(raw, &vids)
	writeJSON(w, 200, map[string]any{"ok": true, "videos": vids})
}

var videoFileRe = regexp.MustCompile(`(?i)^[ >\t]*[0-9]+\.\s+(.+\.bin)\s*$`)
var simVideoFileRe = regexp.MustCompile(`[A-Za-z0-9_\-.~!@#$%^&()']+\.[Bb][Ii][Nn]`)

// Physical firmware numbers complete filenames; do not split filenames at spaces.
func parseVideoList(out string) []map[string]any {
	files := []map[string]any{}
	seen := map[string]bool{}
	physical := strings.Contains(out, "=== Video Files ===")
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		names := []string{}
		if physical {
			if m := videoFileRe.FindStringSubmatch(line); m != nil {
				names = append(names, m[1])
			}
		} else {
			names = simVideoFileRe.FindAllString(line, -1)
		}
		for _, name := range names {
			if !seen[name] {
				seen[name] = true
				src := "builtin"
				if physical || strings.Contains(line, "[sd]") {
					src = "sd"
				}
				files = append(files, map[string]any{"name": name, "src": src, "playing": strings.HasPrefix(line, ">")})
			}
		}
	}
	return files
}

var videoNameRe = regexp.MustCompile(`[^A-Za-z0-9_\-.~]+`)

// POST /api/eviyos/videos/upload — multipart {file, name?, fps?, desc?}.
// Transcodes any input video into the device-native frame format
// (320x80 grayscale, 25600 B/frame — same as the hardware's own *.BIN files)
// using ffmpeg, then registers it in videos.json.
func (a *API) handleVideoUpload(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := a.auth(r); !ok {
		writeErr(w, 401, "auth required")
		return
	}
	if r.Method != "POST" {
		writeErr(w, 405, "POST only")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 512<<20)
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeErr(w, 400, "multipart parse: "+err.Error())
		return
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeErr(w, 400, "file field required")
		return
	}
	defer f.Close()

	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(hdr.Filename), filepath.Ext(hdr.Filename))
	}
	name = videoNameRe.ReplaceAllString(name, "_")
	if name == "" {
		writeErr(w, 400, "bad video name")
		return
	}
	fps := 8 // device-friendly default (real HW ≈15fps budget)
	if v := r.FormValue("fps"); v != "" {
		if n, e := strconv.Atoi(v); e == nil {
			fps = min(max(n, 1), 30)
		}
	}
	desc := strings.TrimSpace(r.FormValue("desc"))

	tmp, err := os.CreateTemp("", "upvid-*")
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, f); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	tmp.Close()

	outPath := filepath.Join(a.vidDir, name+".bin")
	out, err := exec.Command("ffmpeg", "-y", "-i", tmp.Name(), "-an",
		"-vf", "scale=320:80:flags=lanczos,fps="+strconv.Itoa(fps)+",format=gray",
		"-f", "rawvideo", "-pix_fmt", "gray", outPath+".tmp").CombinedOutput()
	if err != nil {
		writeErr(w, 500, "ffmpeg: "+strings.TrimSpace(string(out)))
		return
	}
	st, err := os.Stat(outPath + ".tmp")
	if err != nil || st.Size() == 0 || st.Size()%25600 != 0 {
		os.Remove(outPath + ".tmp")
		writeErr(w, 422, "transcode produced no valid frames")
		return
	}
	if err := os.Rename(outPath+".tmp", outPath); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	frames := int(st.Size() / 25600)
	a.registerVideo(name, desc, fps, frames)
	writeJSON(w, 200, map[string]any{"ok": true, "name": name, "fps": fps, "frames": frames})
}

// registerVideo upserts {name,desc,fps,frames} into <vidDir>/videos.json.
func (a *API) registerVideo(name, desc string, fps, frames int) {
	path := filepath.Join(a.vidDir, "videos.json")
	var vids []map[string]any
	if raw, err := os.ReadFile(path); err == nil {
		json.Unmarshal(raw, &vids)
	}
	entry := map[string]any{"name": name, "fps": fps, "frames": frames, "desc": desc}
	replaced := false
	for i, v := range vids {
		if v["name"] == name {
			vids[i] = entry
			replaced = true
		}
	}
	if !replaced {
		vids = append(vids, entry)
	}
	if raw, err := json.MarshalIndent(vids, "", "  "); err == nil {
		os.WriteFile(path, raw, 0644)
	}
}

// loadVideo reads <vidDir>/<name>.bin (N*25600 bytes) + fps from manifest.
func (a *API) loadVideo(name string) (fps int, frames [][]byte, err error) {
	fps = 12
	if raw, e := os.ReadFile(filepath.Join(a.vidDir, "videos.json")); e == nil {
		var vids []map[string]any
		if json.Unmarshal(raw, &vids) == nil {
			for _, v := range vids {
				if v["name"] == name {
					if f, ok := v["fps"].(float64); ok && f > 0 {
						fps = int(f)
					}
				}
			}
		}
	}
	blob, err := os.ReadFile(filepath.Join(a.vidDir, name+".bin"))
	if err != nil || len(blob) == 0 || len(blob)%25600 != 0 {
		return 0, nil, err
	}
	for off := 0; off+25600 <= len(blob); off += 25600 {
		frames = append(frames, blob[off:off+25600])
	}
	return fps, frames, nil
}
