package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

type OTABatchItem struct {
	DeviceID string   `json:"device_id"`
	State    string   `json:"state"`
	Error    string   `json:"error,omitempty"`
	TaskID   string   `json:"task_id,omitempty"`
	Task     *OTATask `json:"task,omitempty"`
}

func compatibleHW(migration bool, source, target string) string {
	if migration {
		return source
	}
	return target
}

// There is deliberately no public endpoint granting cross-hardware updates.
// A root-created, expiring authorization pins ONE task and ONE verified image hash.
func (o *OTAService) migrationAllowed(t OTATask, f FirmwareRelease, id, current, hw, profile string) bool {
	if id != "EVIYOS-14C19F4A4438" || t.DeviceID != id || t.FromVersion != "1.3.3" || current != "1.3.3" || hw != "1.0.0" || profile != "legacy" || f.Version != "1.3.4" || f.HardwareVersion != "2.0.0" || f.HardwareProfile != "tof_motor" {
		return false
	}
	var count int
	err := o.store.db.QueryRow(`SELECT count(*) FROM ota_hw_migrations WHERE task_id=? AND device_id=? AND sha256=? AND expires_at>? AND expires_at<=? AND consumed_at=0`, t.ID, id, f.SHA256, time.Now().Unix(), t.CreatedAt+86400).Scan(&count)
	return err == nil && count == 1
}
func (a *API) batchItem(id, release string) OTABatchItem {
	item := OTABatchItem{DeviceID: id}
	_, err := a.ota.validateTask(id, release)
	if err != nil {
		item.State = "rejected"
		item.Error = err.Error()
		return item
	}
	a.ota.expire(id)
	if t, err := a.ota.activeTask(id); err == nil {
		if t.ReleaseID == release {
			item.State = t.Status
			item.TaskID = t.ID
			item.Task = &t
			return item
		}
		item.State = "busy"
		item.Error = "device has another OTA task"
		return item
	}
	item.State = "ready"
	if !a.hub.Online(id) {
		item.State = "offline_waiting"
	}
	return item
}
func (a *API) refreshBatch(items []OTABatchItem) []OTABatchItem {
	for i := range items {
		if items[i].TaskID != "" {
			t, err := scanTask(a.store.db.QueryRow("SELECT "+taskColumns+" FROM ota_tasks WHERE id=? AND device_id=?", items[i].TaskID, items[i].DeviceID))
			if err == nil {
				items[i].Task = &t
				items[i].State = t.Status
				items[i].Error = t.Error
			}
		}
	}
	return items
}
func (a *API) handleOTABatches(w http.ResponseWriter, r *http.Request) {
	uid, _, ok := a.auth(r)
	if !ok {
		writeErr(w, 401, "authentication required")
		return
	}
	if a.ota == nil {
		writeErr(w, 503, "OTA unavailable")
		return
	}
	if r.Method == "GET" {
		if r.URL.Path == "/api/eviyos/ota/batches" {
			a.handleOTAOverview(w, r)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/eviyos/ota/batches/")
		if strings.HasPrefix(id, "sb") && a.simOTA != nil {
			a.simOTA.getBatch(w, uid, id)
			return
		}
		var raw string
		if a.store.db.QueryRow("SELECT results FROM ota_batches WHERE id=? AND user_id=?", id, uid).Scan(&raw) != nil {
			writeErr(w, 404, "batch unavailable")
			return
		}
		var items []OTABatchItem
		if json.Unmarshal([]byte(raw), &items) != nil {
			writeErr(w, 500, "invalid batch")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "batch_id": id, "results": a.refreshBatch(items)})
		return
	}
	if r.Method != "POST" {
		writeErr(w, 405, "GET or POST required")
		return
	}
	var in struct {
		Kind      string   `json:"kind"`
		Version   string   `json:"version"`
		DeviceIDs []string `json:"device_ids"`
		ReleaseID string   `json:"release_id"`
		RequestID string   `json:"request_id"`
		Preview   bool     `json:"preview"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 32768)).Decode(&in) != nil || len(in.DeviceIDs) < 1 || len(in.DeviceIDs) > 100 || len(in.RequestID) > 80 {
		writeErr(w, 400, "1..100 devices required")
		return
	}
	if !in.Preview && in.RequestID == "" {
		writeErr(w, 400, "request_id required for idempotent submission")
		return
	}
	if in.Kind == "simulation" {
		if a.simOTA == nil {
			writeErr(w, 422, "模拟升级仅在测试环境启用")
			return
		}
		a.simOTA.handleBatch(w, r, uid, in.DeviceIDs, in.Version, in.RequestID, in.Preview)
		return
	}
	if in.Kind != "" && in.Kind != "native" {
		writeErr(w, 400, "unknown upgrade kind")
		return
	}
	// Authorize every ID BEFORE any side effect, including expiry/creation.
	seen := map[string]bool{}
	ids := []string{}
	for _, id := range in.DeviceIDs {
		if !a.store.IsBound(uid, id) {
			writeErr(w, 403, "device not bound to current user: "+id)
			return
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	body, _ := json.Marshal(struct {
		IDs     []string
		Release string
		Version string `json:",omitempty"`
	}{ids, in.ReleaseID, in.Version})
	digest := sha256.Sum256(body)
	inputHash := hex.EncodeToString(digest[:])
	a.ota.mu.Lock()
	defer a.ota.mu.Unlock()
	batchID := ""
	items := []OTABatchItem{}
	if !in.Preview {
		var oldHash, raw string
		if a.store.db.QueryRow("SELECT id,input_hash,results FROM ota_batches WHERE user_id=? AND request_key=?", uid, in.RequestID).Scan(&batchID, &oldHash, &raw) == nil {
			if oldHash != inputHash {
				writeErr(w, 409, "request_id already used for different input")
				return
			}
			if json.Unmarshal([]byte(raw), &items) != nil {
				writeErr(w, 500, "invalid batch")
				return
			}
		} else {
			batchID = "b" + randHex(12)
			_, err := a.store.db.Exec("INSERT INTO ota_batches(id,user_id,request_key,input_hash,results,created_at) VALUES(?,?,?,?,?,?)", batchID, uid, in.RequestID, inputHash, "[]", time.Now().Unix())
			if err != nil {
				writeErr(w, 500, "batch persistence failed")
				return
			}
		}
	}
	for _, id := range ids {
		processed := false
		for _, it := range items {
			if it.DeviceID == id {
				processed = true
				break
			}
		}
		if processed {
			continue
		}
		releaseID, err := a.ota.resolveRelease(id, in.Version, in.ReleaseID)
		var item OTABatchItem
		if err != nil {
			item = OTABatchItem{DeviceID: id, State: "rejected", Error: err.Error()}
		} else {
			item = a.batchItem(id, releaseID)
		}
		if !in.Preview && (item.State == "ready" || item.State == "offline_waiting") {
			a.hub.mu.RLock()
			session := ""
			if d := a.hub.devs[id]; d != nil {
				session = d.session
			}
			a.hub.mu.RUnlock()
			task, err := a.ota.createTask(id, releaseID, session)
			if err != nil {
				item.State = "rejected"
				item.Error = err.Error()
			} else {
				item.Task = &task
				item.TaskID = task.ID
				item.State = task.Status
			}
		}
		items = append(items, item)
		if !in.Preview {
			raw, err := json.Marshal(items)
			if err == nil {
				_, err = a.store.db.Exec("UPDATE ota_batches SET results=? WHERE id=?", string(raw), batchID)
			}
			if err != nil {
				writeErr(w, 500, "batch progress persistence failed")
				return
			}
		}
	}
	if !in.Preview {
		for _, item := range items {
			if item.TaskID != "" {
				go a.ota.trigger(item.DeviceID)
			}
		}
		items = a.refreshBatch(items)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "batch_id": batchID, "preview": in.Preview, "results": items})
}
