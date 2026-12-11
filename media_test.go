package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMediaExportAndAuthenticatedProgress(t *testing.T) {
	s := testStore(t)
	h := NewHub(s)
	library := t.TempDir()
	dir := t.TempDir()
	m, e := NewMediaService(s, h, library, dir, "https://de.genlyn.com/test")
	if e != nil {
		t.Fatal(e)
	}
	os.WriteFile(filepath.Join(library, "videos.json"), []byte(`[{"name":"test","fps":25}]`), 0600)
	raw := bytes.Repeat([]byte{77}, 25600*2)
	os.WriteFile(filepath.Join(library, "test.bin"), raw, 0600)
	asset, e := m.export("test")
	if e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(filepath.Join(dir, asset.ID+".bin"))
	if e != nil {
		t.Fatal(e)
	}
	hash := sha256.Sum256(b)
	if string(b[:4]) != "EVIY" || binary.LittleEndian.Uint16(b[6:8]) != 2 || binary.LittleEndian.Uint16(b[8:10]) != 40 || binary.LittleEndian.Uint32(b[12:16]) != 16 || !bytes.Equal(b[16:], raw) || asset.SHA256 != hex.EncodeToString(hash[:]) || asset.Size != 51216 {
		t.Fatal("wrong EVIY export", asset)
	}
	again, e := m.export("test")
	if e != nil || again.ID != asset.ID {
		t.Fatal("non deterministic export", e)
	}
	for _, name := range []string{"../test", "/etc/passwd", "test.bin"} {
		if _, e = m.export(name); e == nil {
			t.Fatal("unsafe name accepted", name)
		}
	}
	r := httptest.NewRequest("GET", "/media/bin/"+asset.ID, nil)
	w := httptest.NewRecorder()
	m.download(w, r)
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), b) {
		t.Fatal("asset download", w.Code)
	}
	w = httptest.NewRecorder()
	m.download(w, httptest.NewRequest("GET", "/media/bin/../../etc/passwd", nil))
	if w.Code != 404 {
		t.Fatal("traversal accepted")
	}
	now := time.Now().Unix()
	task := MediaTask{ID: "mtest", DeviceID: "EVIYOS-001122334455", Asset: asset, State: "requested", CreatedAt: now, UpdatedAt: now}
	if e = m.save(task); e != nil {
		t.Fatal(e)
	}
	event := map[string]any{"media_download": map[string]any{"task_id": task.ID, "state": "succeeded", "filename": asset.Filename, "received": float64(asset.Size)}}
	m.RecordEvent("EVIYOS-001122334456", "media_progress", event)
	got, _ := m.task(task.ID)
	if got.State != "requested" {
		t.Fatal("cross device result accepted")
	}
	event["media_download"].(map[string]any)["received"] = float64(1)
	m.RecordEvent(task.DeviceID, "media_progress", event)
	got, _ = m.task(task.ID)
	if got.State != "requested" {
		t.Fatal("incomplete success accepted")
	}
	event["media_download"].(map[string]any)["received"] = float64(asset.Size)
	m.RecordEvent(task.DeviceID, "media_progress", event)
	got, _ = m.task(task.ID)
	if got.State != "succeeded" || m.busy(task.DeviceID) {
		t.Fatal("success missing", got)
	}
}
func TestOTABatchOwnershipCompatibilityIdempotency(t *testing.T) {
	s, o := testOTA(t)
	h := NewHub(s)
	a := &API{store: s, ota: o, hub: h}
	uid, _ := s.CreateUser("owner", "hash")
	s.CreateSession("token", uid, time.Hour)
	ids := []string{"EVIYOS-001122334455", "EVIYOS-001122334456", "EVIYOS-001122334457"}
	for i, id := range ids {
		s.RegisterDevice(id, "hash", "1.3.3", "")
		hw, profile := "1.0.0", "legacy"
		if i == 2 {
			hw = "2.0.0"
			profile = "tof_motor"
		}
		s.saveMetadata(id, DeviceMetadata{Transport: "mqtt", HardwareVersion: hw, HardwareProfile: profile})
		s.Bind(uid, id)
	}
	f, _ := validateFirmware(testImage("1.3.4", "1.0.0", "legacy"), "1.0.0", "")
	f, e := o.saveRelease(testImage("1.3.4", "1.0.0", "legacy"), f, uid)
	if e != nil {
		t.Fatal(e)
	}
	call := func(ids []string, key string, preview bool) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"device_ids": ids, "release_id": f.ID, "request_id": key, "preview": preview})
		r := httptest.NewRequest("POST", "/api/eviyos/ota/batches", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer token")
		w := httptest.NewRecorder()
		a.handleOTABatches(w, r)
		return w
	}
	if w := call(append(ids, "EVIYOS-FFFFFFFFFFFF"), "denied", false); w.Code != 403 {
		t.Fatal("unowned allowed", w.Body.String())
	}
	var count int
	s.db.QueryRow("SELECT count(*) FROM ota_tasks").Scan(&count)
	if count != 0 {
		t.Fatal("partial unauthorized write")
	}
	w := call(ids, "", true)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	s.db.QueryRow("SELECT count(*) FROM ota_tasks").Scan(&count)
	if count != 0 {
		t.Fatal("preview created tasks")
	}
	w = call(ids, "same-request", false)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var first map[string]any
	json.Unmarshal(w.Body.Bytes(), &first)
	w = call(ids, "same-request", false)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var second map[string]any
	json.Unmarshal(w.Body.Bytes(), &second)
	if first["batch_id"] != second["batch_id"] {
		t.Fatal("duplicate batch")
	}
	s.db.QueryRow("SELECT count(*) FROM ota_tasks").Scan(&count)
	if count != 2 {
		t.Fatal("expected two compatible tasks", count)
	}
	if w = call(ids[:1], "same-request", false); w.Code != 409 {
		t.Fatal("key reuse with different input")
	}
}
func TestRestrictedHardwareMigration(t *testing.T) {
	s, o := testOTA(t)
	id := "EVIYOS-14C19F4A4438"
	s.RegisterDevice(id, "hash", "1.3.3", "")
	s.saveMetadata(id, DeviceMetadata{Transport: "mqtt", HardwareVersion: "1.0.0", HardwareProfile: "legacy"})
	image := testImage("1.3.4", "2.0.0", "tof_motor")
	f, _ := validateFirmware(image, "2.0.0", "")
	f, _ = o.saveRelease(image, f, 1)
	if _, err := o.createTask(id, f.ID, "old"); err == nil {
		t.Fatal("ordinary cross HW task accepted")
	}
	now := time.Now().Unix()
	task := OTATask{ID: "ocontrolled", DeviceID: id, FromVersion: "1.3.3", CreatedAt: now}
	if o.migrationAllowed(task, f, id, "1.3.3", "1.0.0", "legacy") {
		t.Fatal("unapproved migration")
	}
	s.db.Exec("INSERT INTO ota_hw_migrations(task_id,device_id,sha256,expires_at) VALUES(?,?,?,?)", task.ID, id, f.SHA256, now+86400)
	if !o.migrationAllowed(task, f, id, "1.3.3", "1.0.0", "legacy") {
		t.Fatal("approved migration rejected")
	}
	if o.migrationAllowed(task, f, "EVIYOS-001122334455", "1.3.3", "1.0.0", "legacy") || o.migrationAllowed(task, f, id, "1.3.2", "1.0.0", "legacy") {
		t.Fatal("migration scope escaped")
	}
	wrong := f
	wrong.SHA256 = "wrong"
	if o.migrationAllowed(task, wrong, id, "1.3.3", "1.0.0", "legacy") {
		t.Fatal("unpinned image allowed")
	}
	s.db.Exec("UPDATE ota_hw_migrations SET consumed_at=?", now)
	if o.migrationAllowed(task, f, id, "1.3.3", "1.0.0", "legacy") {
		t.Fatal("reused authorization")
	}
}

func TestMediaRebootAndBackendReconnect(t *testing.T) {
	s := testStore(t)
	m, e := NewMediaService(s, NewHub(s), t.TempDir(), t.TempDir(), "https://de.genlyn.com/test")
	if e != nil {
		t.Fatal(e)
	}
	t1 := MediaTask{ID: "mreboot", DeviceID: "EVIYOS-001122334455", State: "downloading", BootSession: "old", CreatedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix()}
	if e = m.save(t1); e != nil {
		t.Fatal(e)
	}
	m.OnLogin(t1.DeviceID, "old")
	got, _ := m.task(t1.ID)
	if got.State != "downloading" {
		t.Fatal("backend reconnect lost ongoing task")
	}
	m.OnLogin(t1.DeviceID, "new")
	got, _ = m.task(t1.ID)
	if got.State != "failed" || m.busy(t1.DeviceID) {
		t.Fatal("reboot did not release task", got)
	}
}
