package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var assetIDPattern = regexp.MustCompile(`^a[0-9a-f]{24}$`)
var libraryNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

type MediaAsset struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Filename string `json:"filename"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	Frames   int    `json:"frames"`
	Delay    int    `json:"frame_delay_ms"`
}
type MediaTask struct {
	BootSession string     `json:"-"`
	ID          string     `json:"id"`
	DeviceID    string     `json:"device_id"`
	Asset       MediaAsset `json:"asset"`
	State       string     `json:"state"`
	Error       string     `json:"error"`
	Received    int64      `json:"received"`
	PlayAfter   bool       `json:"play_after"`
	CreatedAt   int64      `json:"created_at"`
	UpdatedAt   int64      `json:"updated_at"`
}
type MediaService struct {
	store                    *Store
	hub                      *Hub
	library, directory, base string
	mu                       sync.Mutex
}

func NewMediaService(s *Store, h *Hub, library, dir, base string) (*MediaService, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS media_assets(id TEXT PRIMARY KEY,payload TEXT NOT NULL); CREATE TABLE IF NOT EXISTS media_tasks(id TEXT PRIMARY KEY,device_id TEXT NOT NULL,state TEXT NOT NULL,payload TEXT NOT NULL,updated_at INTEGER NOT NULL,boot_session TEXT NOT NULL DEFAULT ''); CREATE UNIQUE INDEX IF NOT EXISTS idx_media_one_active ON media_tasks(device_id) WHERE state IN ('requested','downloading','cancel_requested');`)
	if err != nil {
		return nil, err
	}
	return &MediaService{store: s, hub: h, library: library, directory: dir, base: strings.TrimRight(base, "/")}, nil
}
func (m *MediaService) busy(id string) bool {
	var n int
	_ = m.store.db.QueryRow(`SELECT count(*) FROM media_tasks WHERE device_id=? AND state IN ('requested','downloading','cancel_requested') AND updated_at>?`, id, time.Now().Unix()-86400).Scan(&n)
	return n > 0
}
func (m *MediaService) task(id string) (MediaTask, error) {
	var t MediaTask
	var raw string
	err := m.store.db.QueryRow("SELECT payload,boot_session FROM media_tasks WHERE id=?", id).Scan(&raw, &t.BootSession)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &t)
	}
	return t, err
}
func (m *MediaService) save(t MediaTask) error {
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	_, err = m.store.db.Exec(`INSERT INTO media_tasks(id,device_id,state,payload,updated_at,boot_session) VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET state=excluded.state,payload=excluded.payload,updated_at=excluded.updated_at`, t.ID, t.DeviceID, t.State, string(raw), t.UpdatedAt, t.BootSession)
	return err
}
func (m *MediaService) export(name string) (MediaAsset, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !libraryNamePattern.MatchString(name) {
		return MediaAsset{}, errors.New("invalid library name")
	}
	var list []struct {
		Name string  `json:"name"`
		FPS  float64 `json:"fps"`
	}
	raw, err := os.ReadFile(filepath.Join(m.library, "videos.json"))
	if err != nil {
		return MediaAsset{}, err
	}
	if err = json.Unmarshal(raw, &list); err != nil {
		return MediaAsset{}, err
	}
	fps := 0.0
	for _, v := range list {
		if v.Name == name {
			fps = v.FPS
			break
		}
	}
	if fps < 1 || fps > 120 {
		return MediaAsset{}, errors.New("video not registered or FPS invalid")
	}
	src, err := os.Open(filepath.Join(m.library, name+".bin"))
	if err != nil {
		return MediaAsset{}, err
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil {
		return MediaAsset{}, err
	}
	frames := st.Size() / 25600
	if !st.Mode().IsRegular() || st.Size()%25600 != 0 || frames < 1 || frames > 65535 {
		return MediaAsset{}, errors.New("video must contain 1..65535 raw frames")
	}
	header := make([]byte, 16)
	copy(header, "EVIY")
	binary.LittleEndian.PutUint16(header[4:6], 1)
	binary.LittleEndian.PutUint16(header[6:8], uint16(frames))
	delay := int(1000/fps + 0.5)
	binary.LittleEndian.PutUint16(header[8:10], uint16(delay))
	binary.LittleEndian.PutUint32(header[12:16], 16)
	dst, err := os.CreateTemp(m.directory, ".export-")
	if err != nil {
		return MediaAsset{}, err
	}
	defer os.Remove(dst.Name())
	defer dst.Close()
	hash := sha256.New()
	writer := io.MultiWriter(dst, hash)
	if _, err = writer.Write(header); err != nil {
		return MediaAsset{}, err
	}
	n, err := io.Copy(writer, src)
	if err != nil || n != st.Size() {
		return MediaAsset{}, errors.New("video changed during export")
	}
	if err = dst.Sync(); err != nil {
		return MediaAsset{}, err
	}
	if err = dst.Close(); err != nil {
		return MediaAsset{}, err
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	a := MediaAsset{ID: "a" + sum[:24], Name: name, Filename: "V" + strings.ToUpper(sum[:7]) + ".BIN", SHA256: sum, Size: n + 16, Frames: int(frames), Delay: delay}
	if err = os.Rename(dst.Name(), filepath.Join(m.directory, a.ID+".bin")); err != nil {
		return MediaAsset{}, err
	}
	body, _ := json.Marshal(a)
	_, err = m.store.db.Exec(`INSERT INTO media_assets(id,payload) VALUES(?,?) ON CONFLICT(id) DO NOTHING`, a.ID, string(body))
	return a, err
}
func (m *MediaService) asset(id string) (MediaAsset, error) {
	var a MediaAsset
	var raw string
	err := m.store.db.QueryRow("SELECT payload FROM media_assets WHERE id=?", id).Scan(&raw)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &a)
	}
	return a, err
}
func (m *MediaService) download(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/media/bin/")
	if !assetIDPattern.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	a, err := m.asset(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, a.Filename))
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeFile(w, r, filepath.Join(m.directory, id+".bin"))
}
func (a *API) handleMediaDownload(w http.ResponseWriter, r *http.Request, id, action string) {
	m := a.media
	if m == nil {
		writeErr(w, 503, "media service unavailable")
		return
	}
	if r.Method == "GET" {
		var raw string
		err := m.store.db.QueryRow("SELECT payload FROM media_tasks WHERE device_id=? ORDER BY updated_at DESC,rowid DESC LIMIT 1", id).Scan(&raw)
		if err != nil {
			writeJSON(w, 200, map[string]any{"ok": true, "task": nil})
			return
		}
		var t MediaTask
		if json.Unmarshal([]byte(raw), &t) != nil {
			writeErr(w, 500, "invalid task")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "task": t})
		return
	}
	if r.Method != "POST" {
		writeErr(w, 405, "GET or POST required")
		return
	}
	var in struct {
		AssetID   string `json:"asset_id"`
		Name      string `json:"name"`
		PlayAfter bool   `json:"play_after"`
		TaskID    string `json:"task_id"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in) != nil {
		writeErr(w, 400, "invalid request")
		return
	}
	if action == "media-cancel" {
		t, err := m.task(in.TaskID)
		if err != nil || t.DeviceID != id {
			writeErr(w, 404, "task unavailable")
			return
		}
		if t.State != "requested" && t.State != "downloading" && t.State != "cancel_requested" {
			writeErr(w, 409, "task already finished")
			return
		}
		rsp, err := a.hub.SendCmd(id, "video_cancel", "")
		if err != nil || !rsp.OK {
			writeErr(w, 502, "cancel not confirmed by device")
			return
		}
		m.mu.Lock()
		t, err = m.task(in.TaskID)
		if err == nil && (t.State == "requested" || t.State == "downloading") {
			t.State = "cancel_requested"
			t.UpdatedAt = time.Now().Unix()
			err = m.save(t)
		}
		m.mu.Unlock()
		if err != nil {
			writeErr(w, 500, "cancel persistence failed")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "task": t})
		return
	}
	meta := a.hub.Metadata(id)
	if meta.Transport != "mqtt" || !hasCapability(meta, "https_sd_download_v1") {
		writeErr(w, 422, "requires firmware 1.3.4 HTTPS SD download capability")
		return
	}
	if !a.hub.Online(id) {
		writeErr(w, 409, "device offline")
		return
	}
	if a.ota != nil {
		if _, err := a.ota.activeTask(id); err == nil {
			writeErr(w, 409, "firmware OTA active")
			return
		}
	}
	var asset MediaAsset
	var err error
	if in.AssetID != "" {
		asset, err = m.asset(in.AssetID)
	} else {
		asset, err = m.export(in.Name)
	}
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	a.hub.mu.RLock()
	session := ""
	if d := a.hub.devs[id]; d != nil {
		session = d.session
	}
	a.hub.mu.RUnlock()
	now := time.Now().Unix()
	t := MediaTask{BootSession: session, ID: "m" + randHex(12), DeviceID: id, Asset: asset, State: "requested", PlayAfter: in.PlayAfter, CreatedAt: now, UpdatedAt: now}
	m.mu.Lock()
	if m.busy(id) {
		m.mu.Unlock()
		writeErr(w, 409, "video task active")
		return
	}
	err = m.save(t)
	m.mu.Unlock()
	if err != nil {
		writeErr(w, 409, "task creation failed")
		return
	}
	go func() {
		play := 0
		if t.PlayAfter {
			play = 1
		}
		arg := fmt.Sprintf("%s %s %s %d %s %d", t.ID, asset.ID, asset.SHA256, asset.Size, asset.Filename, play)
		rsp, e := a.hub.SendCmd(id, "video_download", arg)
		if e != nil || !rsp.OK {
			m.mu.Lock()
			defer m.mu.Unlock()
			current, e2 := m.task(t.ID)
			if e2 == nil && current.State == "requested" {
				current.State = "failed"
				current.Error = "device did not accept download"
				current.UpdatedAt = time.Now().Unix()
				_ = m.save(current)
			}
		}
	}()
	writeJSON(w, 202, map[string]any{"ok": true, "task": t})
}
func (m *MediaService) RecordEvent(id, event string, data map[string]any) {
	if event != "media_progress" {
		return
	}
	body, ok := data["media_download"].(map[string]any)
	if !ok {
		return
	}
	key, _ := body["task_id"].(string)
	state, _ := body["state"].(string)
	if state != "downloading" && state != "succeeded" && state != "failed" && state != "cancelled" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.task(key)
	if err != nil || t.DeviceID != id || (t.State != "requested" && t.State != "downloading" && t.State != "cancel_requested") {
		return
	}
	filename, _ := body["filename"].(string)
	if filename != t.Asset.Filename {
		return
	}
	received, _ := body["received"].(float64)
	if received < 0 || received > float64(t.Asset.Size) {
		return
	}
	if state == "succeeded" && int64(received) != t.Asset.Size {
		return
	}
	t.State = state
	t.Received = int64(received)
	t.Error, _ = body["error"].(string)
	t.UpdatedAt = time.Now().Unix()
	_ = m.save(t)
}

// A real reboot loses the volatile download job; a backend reconnect does not.
func (m *MediaService) OnLogin(id, session string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows, err := m.store.db.Query("SELECT id FROM media_tasks WHERE device_id=? AND boot_session<>? AND state IN ('requested','downloading','cancel_requested')", id, session)
	if err != nil {
		return
	}
	ids := []string{}
	for rows.Next() {
		var key string
		if rows.Scan(&key) == nil {
			ids = append(ids, key)
		}
	}
	rows.Close()
	for _, key := range ids {
		t, err := m.task(key)
		if err == nil {
			t.State = "failed"
			t.Error = "device rebooted; retry download from beginning"
			t.UpdatedAt = time.Now().Unix()
			_ = m.save(t)
		}
	}
}
