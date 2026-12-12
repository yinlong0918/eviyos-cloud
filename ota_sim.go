package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

var simVersions = []string{"1.5.1-farm", "1.5.2-farm", "1.5.3-farm"}

func simulationID(id string) bool {
	return id == "EVIYOS-VSIM01" || id == "EVIYOS-VSIM02" || id == "EVIYOS-VSIM03" || id == "EVIYOS-VSIM04"
}
func validSimVersion(v string) bool {
	for _, version := range simVersions {
		if version == v {
			return true
		}
	}
	return false
}
func simVersionNewer(target, current string) bool {
	if !strings.HasSuffix(target, "-farm") || !strings.HasSuffix(current, "-farm") {
		return false
	}
	cmp, err := compareVersion(strings.TrimSuffix(target, "-farm"), strings.TrimSuffix(current, "-farm"))
	return err == nil && cmp > 0
}

type SimOTAService struct {
	store *Store
	hub   *Hub
	mu    sync.Mutex
}

func NewSimOTAService(s *Store, h *Hub) (*SimOTAService, error) {
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS sim_ota_tasks(id TEXT PRIMARY KEY,device_id TEXT NOT NULL,state TEXT NOT NULL,payload TEXT NOT NULL,boot_session TEXT NOT NULL DEFAULT '',updated_at INTEGER NOT NULL);
 CREATE UNIQUE INDEX IF NOT EXISTS sim_ota_one_active ON sim_ota_tasks(device_id) WHERE state IN ('pending','requested','downloading','reboot_pending');
 CREATE TABLE IF NOT EXISTS sim_ota_batches(id TEXT PRIMARY KEY,user_id INTEGER NOT NULL,request_key TEXT NOT NULL,input_hash TEXT NOT NULL,results TEXT NOT NULL,created_at INTEGER NOT NULL,UNIQUE(user_id,request_key));`)
	if err != nil {
		return nil, err
	}
	service := &SimOTAService{store: s, hub: h}
	if err = service.seedExamples(); err != nil {
		return nil, err
	}
	go func() {
		for range time.NewTicker(10 * time.Second).C {
			service.expire()
		}
	}()
	return service, nil
}
func (s *SimOTAService) task(id string) (OTATask, error) {
	var t OTATask
	var raw, session string
	err := s.store.db.QueryRow("SELECT payload,boot_session FROM sim_ota_tasks WHERE id=?", id).Scan(&raw, &session)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &t)
	}
	t.BootSession = session
	return t, err
}
func (s *SimOTAService) save(t OTATask) error {
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	_, err = s.store.db.Exec(`INSERT INTO sim_ota_tasks(id,device_id,state,payload,boot_session,updated_at) VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET state=excluded.state,payload=excluded.payload,boot_session=excluded.boot_session,updated_at=excluded.updated_at`, t.ID, t.DeviceID, t.Status, string(raw), t.BootSession, t.UpdatedAt)
	return err
}
func (s *SimOTAService) active(id string) (OTATask, error) {
	var key string
	err := s.store.db.QueryRow("SELECT id FROM sim_ota_tasks WHERE device_id=? AND state IN ('pending','requested','downloading','reboot_pending')", id).Scan(&key)
	if err != nil {
		return OTATask{}, err
	}
	return s.task(key)
}
func (s *SimOTAService) history(id string) []OTATask {
	rows, err := s.store.db.Query("SELECT payload FROM sim_ota_tasks WHERE device_id=? ORDER BY updated_at DESC,id DESC LIMIT 20", id)
	if err != nil {
		return nil
	}
	defer rows.Close()
	list := []OTATask{}
	for rows.Next() {
		var raw string
		var t OTATask
		if rows.Scan(&raw) == nil && json.Unmarshal([]byte(raw), &t) == nil {
			list = append(list, t)
		}
	}
	return list
}
func (s *SimOTAService) seedExamples() error {
	for i, state := range []string{"succeeded", "failed", "cancelled"} {
		id := fmt.Sprintf("EVIYOS-VSIM%02d", i+1)
		if !s.store.DeviceExists(id) {
			continue
		}
		key := fmt.Sprintf("example-vsim-ota-%02d", i+1)
		if _, err := s.task(key); err == nil {
			continue
		}
		now := time.Now().Unix() - 3600 - int64(i*600)
		pct := 100
		reason := ""
		from, target := "1.4.9-farm", "1.5.0-farm"
		if state != "succeeded" {
			from, target = "1.5.0-farm", "1.5.1-farm"
			pct = 40
		}
		if state == "failed" {
			reason = "示例：模拟下载失败"
		}
		if state == "cancelled" {
			reason = "示例：用户取消任务"
		}
		t := OTATask{ID: key, Kind: "simulation", DeviceID: id, FromVersion: from, TargetVersion: target, Status: state, Error: reason, CreatedAt: now - 12, UpdatedAt: now, Progress: &pct, Sample: true}
		if err := s.save(t); err != nil {
			return err
		}
	}
	return nil
}
func (s *SimOTAService) expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.store.db.Query("SELECT id FROM sim_ota_tasks WHERE state IN ('pending','requested','downloading','reboot_pending') AND updated_at<?", time.Now().Unix()-90)
	if err != nil {
		return
	}
	keys := []string{}
	for rows.Next() {
		var key string
		if rows.Scan(&key) == nil {
			keys = append(keys, key)
		}
	}
	rows.Close()
	for _, key := range keys {
		t, err := s.task(key)
		if err != nil {
			continue
		}
		if t.Status == "pending" && t.ExpiresAt > time.Now().Unix() {
			continue
		}
		t.Status = "failed"
		t.Error = "模拟设备升级超时或任务已过期"
		t.UpdatedAt = time.Now().Unix()
		_ = s.save(t)
	}
}
func (s *SimOTAService) preflight(id, version string) OTABatchItem {
	item := OTABatchItem{DeviceID: id, State: "rejected"}
	if !simulationID(id) {
		item.Error = "所选模拟升级包不适用于此设备"
		return item
	}
	if !validSimVersion(version) {
		item.Error = "模拟升级包不存在"
		return item
	}
	meta := s.hub.Metadata(id)
	if meta.Transport != "websocket" {
		item.Error = "不是已登记的模拟设备"
		return item
	}
	var current string
	if s.store.db.QueryRow("SELECT fw FROM devices WHERE device_id=?", id).Scan(&current) != nil {
		item.Error = "设备不存在"
		return item
	}
	if !simVersionNewer(version, current) {
		item.Error = "目标版本必须高于当前模拟版本"
		return item
	}
	if t, err := s.active(id); err == nil {
		if t.TargetVersion == version {
			item.State = t.Status
			item.TaskID = t.ID
			item.Task = &t
		} else {
			item.State = "busy"
			item.Error = "设备已有升级任务"
		}
		return item
	}
	item.State = "ready"
	if !s.hub.Online(id) {
		item.State = "offline_waiting"
	}
	return item
}
func (s *SimOTAService) handleBatch(w http.ResponseWriter, r *http.Request, uid int64, ids []string, version, key string, preview bool) {
	seen := map[string]bool{}
	unique := []string{}
	for _, id := range ids {
		if !s.store.IsBound(uid, id) {
			writeErr(w, 403, "device not bound to current user: "+id)
			return
		}
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	sort.Strings(unique)
	body, _ := json.Marshal(struct {
		IDs     []string
		Version string
	}{unique, version})
	hash := sha256.Sum256(body)
	digest := hex.EncodeToString(hash[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	batchID := ""
	items := []OTABatchItem{}
	if !preview {
		var oldHash, raw string
		if s.store.db.QueryRow("SELECT id,input_hash,results FROM sim_ota_batches WHERE user_id=? AND request_key=?", uid, key).Scan(&batchID, &oldHash, &raw) == nil {
			if digest != oldHash {
				writeErr(w, 409, "request_id already used for different input")
				return
			}
			if json.Unmarshal([]byte(raw), &items) != nil {
				writeErr(w, 500, "invalid batch")
				return
			}
		} else {
			batchID = "sb" + randHex(12)
			if _, err := s.store.db.Exec("INSERT INTO sim_ota_batches(id,user_id,request_key,input_hash,results,created_at) VALUES(?,?,?,?,?,?)", batchID, uid, key, digest, "[]", time.Now().Unix()); err != nil {
				writeErr(w, 500, "batch persistence failed")
				return
			}
		}
	}
	for _, id := range unique {
		processed := false
		for _, old := range items {
			if old.DeviceID == id {
				processed = true
			}
		}
		if processed {
			continue
		}
		item := s.preflight(id, version)
		if !preview && (item.State == "ready" || item.State == "offline_waiting") {
			var current string
			_ = s.store.db.QueryRow("SELECT fw FROM devices WHERE device_id=?", id).Scan(&current)
			now := time.Now().Unix()
			pct := 0
			t := OTATask{ID: "so" + randHex(12), Kind: "simulation", DeviceID: id, FromVersion: current, TargetVersion: version, Status: "pending", CreatedAt: now, UpdatedAt: now, ExpiresAt: now + 86400, Progress: &pct}
			if err := s.save(t); err != nil {
				item.State = "rejected"
				item.Error = "任务保存失败"
			} else {
				item.TaskID = t.ID
				item.Task = &t
				item.State = t.Status
			}
		}
		items = append(items, item)
		if !preview {
			raw, _ := json.Marshal(items)
			if _, err := s.store.db.Exec("UPDATE sim_ota_batches SET results=? WHERE id=?", string(raw), batchID); err != nil {
				writeErr(w, 500, "batch persistence failed")
				return
			}
		}
	}
	if !preview {
		for _, item := range items {
			if item.TaskID != "" {
				go s.trigger(item.DeviceID)
			}
		}
		items = s.refresh(items)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "batch_id": batchID, "kind": "simulation", "preview": preview, "results": items})
}
func (s *SimOTAService) trigger(id string) {
	s.mu.Lock()
	if !s.hub.Online(id) {
		s.mu.Unlock()
		return
	}
	t, err := s.active(id)
	if err != nil || t.Status != "pending" {
		s.mu.Unlock()
		return
	}
	s.hub.mu.RLock()
	d := s.hub.devs[id]
	s.hub.mu.RUnlock()
	if d == nil || d.transport != "websocket" {
		s.mu.Unlock()
		return
	}
	if !simVersionNewer(t.TargetVersion, d.fw) {
		t.Status = "failed"
		t.Error = "设备版本已变化，拒绝同版本或降级"
		t.UpdatedAt = time.Now().Unix()
		_ = s.save(t)
		s.mu.Unlock()
		return
	}
	t.Status = "requested"
	t.BootSession = d.session
	t.Attempts++
	t.UpdatedAt = time.Now().Unix()
	if s.save(t) != nil {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	if err = d.writeJSON(&DevMsg{Type: "ota", ID: t.ID, Ver: t.TargetVersion, URL: "/fw/simulator/" + t.TargetVersion + ".json"}); err != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		current, e := s.task(t.ID)
		if e == nil && current.Status == "requested" {
			current.Status = "pending"
			current.Error = "等待模拟设备重新连接"
			current.UpdatedAt = time.Now().Unix()
			_ = s.save(current)
		}
	}
}
func (s *SimOTAService) OnLogin(id, version, session string) {
	s.mu.Lock()
	t, err := s.active(id)
	if err == nil && t.Status == "reboot_pending" && t.TargetVersion == version && t.BootSession != session {
		pct := 100
		t.Progress = &pct
		t.Status = "succeeded"
		t.ActualVersion = version
		t.Error = ""
		t.UpdatedAt = time.Now().Unix()
		_ = s.save(t)
	}
	s.mu.Unlock()
	go s.trigger(id)
}
func (s *SimOTAService) RecordEvent(d *DevConn, event string, data map[string]any) {
	if !simulationID(d.id) {
		return
	}
	key, _ := data["task_id"].(string)
	if key == "" {
		return
	}
	s.hub.mu.RLock()
	current := s.hub.devs[d.id] == d
	s.hub.mu.RUnlock()
	if !current {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.task(key)
	if err != nil || t.Sample || t.DeviceID != d.id || t.BootSession != d.session || (t.Status != "requested" && t.Status != "downloading" && t.Status != "reboot_pending") {
		return
	}
	ver, _ := data["ver"].(string)
	if ver != t.TargetVersion {
		return
	}
	switch event {
	case "ota_start":
		if t.Status != "reboot_pending" {
			t.Status = "downloading"
		}
	case "ota_progress":
		pct, ok := data["pct"].(float64)
		if !ok || pct < 0 || pct > 100 || pct != float64(int(pct)) || t.Status == "reboot_pending" {
			return
		}
		n := int(pct)
		if t.Progress != nil && n < *t.Progress {
			return
		}
		t.Progress = &n
		t.Status = "downloading"
	case "ota_done":
		pct := 100
		t.Progress = &pct
		t.Status = "reboot_pending"
	case "ota_fail":
		t.Status = "failed"
		t.Error, _ = data["err"].(string)
		if len(t.Error) > 500 {
			t.Error = t.Error[:500]
		}
	default:
		return
	}
	t.UpdatedAt = time.Now().Unix()
	_ = s.save(t)
}
func (s *SimOTAService) refresh(items []OTABatchItem) []OTABatchItem {
	for i := range items {
		if t, err := s.task(items[i].TaskID); err == nil {
			items[i].Task = &t
			items[i].State = t.Status
			items[i].Error = t.Error
		}
	}
	return items
}
func (s *SimOTAService) getBatch(w http.ResponseWriter, uid int64, id string) {
	var raw string
	if s.store.db.QueryRow("SELECT results FROM sim_ota_batches WHERE id=? AND user_id=?", id, uid).Scan(&raw) != nil {
		writeErr(w, 404, "batch unavailable")
		return
	}
	var items []OTABatchItem
	if json.Unmarshal([]byte(raw), &items) != nil {
		writeErr(w, 500, "invalid batch")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "batch_id": id, "kind": "simulation", "results": s.refresh(items)})
}

// Read model shared by the device selection and persistent batch/history panels.
func (a *API) handleOTAOverview(w http.ResponseWriter, r *http.Request) {
	uid, _, ok := a.auth(r)
	if !ok {
		writeErr(w, 401, "authentication required")
		return
	}
	if r.Method != "GET" {
		writeErr(w, 405, "GET required")
		return
	}
	devices, err := a.store.UserDevices(uid)
	if err != nil {
		writeErr(w, 500, "device read failed")
		return
	}
	list := []map[string]any{}
	for _, d := range devices {
		kind := "native"
		tasks := []OTATask{}
		if a.ota != nil {
			tasks, _ = a.ota.tasks(d.DeviceID)
		}
		for i := range tasks {
			tasks[i].Kind = "native"
		}
		if a.simOTA != nil && simulationID(d.DeviceID) {
			kind = "simulation"
			tasks = append(tasks, a.simOTA.history(d.DeviceID)...)
		}
		sort.SliceStable(tasks, func(i, j int) bool {
			if tasks[i].UpdatedAt == tasks[j].UpdatedAt {
				return tasks[i].ID > tasks[j].ID
			}
			return tasks[i].UpdatedAt > tasks[j].UpdatedAt
		})
		var latest *OTATask
		if len(tasks) > 0 {
			copy := tasks[0]
			latest = &copy
		}
		list = append(list, map[string]any{"device_id": d.DeviceID, "kind": kind, "current_version": d.FW, "latest_task": latest})
	}
	batches := []map[string]any{}
	for _, table := range []string{"ota_batches", "sim_ota_batches"} {
		if table == "sim_ota_batches" && a.simOTA == nil {
			continue
		}
		rows, e := a.store.db.Query("SELECT id,results,created_at FROM "+table+" WHERE user_id=? ORDER BY created_at DESC,id DESC LIMIT 20", uid)
		if e != nil {
			continue
		}
		temp := []map[string]any{}
		for rows.Next() {
			var id, raw string
			var created int64
			if rows.Scan(&id, &raw, &created) != nil {
				continue
			}
			var items []OTABatchItem
			if json.Unmarshal([]byte(raw), &items) != nil {
				continue
			}
			kind := "native"
			if table == "sim_ota_batches" {
				kind = "simulation"
			}
			temp = append(temp, map[string]any{"id": id, "kind": kind, "created_at": created, "results": items})
		}
		rows.Close()
		for _, b := range temp {
			items := b["results"].([]OTABatchItem)
			if b["kind"] == "simulation" {
				items = a.simOTA.refresh(items)
			} else if a.ota != nil {
				items = a.refreshBatch(items)
			}
			b["results"] = items
			batches = append(batches, b)
		}
	}
	sort.SliceStable(batches, func(i, j int) bool { return batches[i]["created_at"].(int64) > batches[j]["created_at"].(int64) })
	if len(batches) > 20 {
		batches = batches[:20]
	}
	versions := []string{}
	if a.simOTA != nil {
		versions = simVersions
	}
	writeJSON(w, 200, map[string]any{"ok": true, "devices": list, "batches": batches, "simulation_versions": versions})
}
