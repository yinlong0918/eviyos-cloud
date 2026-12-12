package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func simTestAPI(t *testing.T) (*API, int64) {
	t.Helper()
	store, ota := testOTA(t)
	uid, _ := store.CreateUser("sim-owner", "hash")
	store.CreateSession("sim-token", uid, time.Hour)
	hub := NewHub(store)
	for _, id := range []string{"EVIYOS-VSIM01", "EVIYOS-VSIM02", "EVIYOS-VSIM03", "EVIYOS-VSIM04"} {
		store.RegisterDevice(id, "hash", "1.5.0-farm", "")
		store.Bind(uid, id)
		store.saveMetadata(id, DeviceMetadata{Transport: "websocket", Simulated: true})
	}
	sim, err := NewSimOTAService(store, hub)
	if err != nil {
		t.Fatal(err)
	}
	return &API{store: store, ota: ota, hub: hub, simOTA: sim}, uid
}
func simBatch(t *testing.T, a *API, body string) (*httptest.ResponseRecorder, struct {
	BatchID string         `json:"batch_id"`
	Results []OTABatchItem `json:"results"`
}) {
	t.Helper()
	r := httptest.NewRequest("POST", "/api/eviyos/ota/batches", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer sim-token")
	w := httptest.NewRecorder()
	a.handleOTABatches(w, r)
	var result struct {
		BatchID string         `json:"batch_id"`
		Results []OTABatchItem `json:"results"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &result)
	return w, result
}
func TestSimOTAExamplesAndBatchIsolation(t *testing.T) {
	a, uid := simTestAPI(t)
	for i, id := range []string{"EVIYOS-VSIM01", "EVIYOS-VSIM02", "EVIYOS-VSIM03", "EVIYOS-VSIM04"} {
		history := a.simOTA.history(id)
		if i < 3 {
			if len(history) != 1 || !history[0].Sample {
				t.Fatal("example missing", id)
			}
		} else if len(history) != 0 {
			t.Fatal("fourth device should have no example")
		}
		if _, e := a.simOTA.active(id); e == nil {
			t.Fatal("example became active")
		}
		var fw string
		a.store.db.QueryRow("SELECT fw FROM devices WHERE device_id=?", id).Scan(&fw)
		if fw != "1.5.0-farm" {
			t.Fatal("example changed version")
		}
	}
	native := "EVIYOS-001122334455"
	a.store.RegisterDevice(native, "hash", "1.3.4", "")
	a.store.Bind(uid, native)
	a.store.saveMetadata(native, DeviceMetadata{Transport: "mqtt", HardwareVersion: "1.0.0", HardwareProfile: "legacy"})
	w, pre := simBatch(t, a, `{"kind":"simulation","version":"1.5.1-farm","device_ids":["EVIYOS-VSIM01","`+native+`"],"preview":true}`)
	if w.Code != 200 || len(pre.Results) != 2 || pre.Results[0].State != "rejected" || pre.Results[1].State != "offline_waiting" {
		t.Fatal(w.Body.String())
	}
	if _, e := a.simOTA.active("EVIYOS-VSIM01"); e == nil {
		t.Fatal("preview created task")
	}
	w, _ = simBatch(t, a, `{"kind":"simulation","version":"1.5.1-farm","request_id":"unauthorized","device_ids":["EVIYOS-VSIM01","EVIYOS-UNBOUND"]}`)
	if w.Code != 403 {
		t.Fatal("unbound accepted", w.Code)
	}
	if _, e := a.simOTA.active("EVIYOS-VSIM01"); e == nil {
		t.Fatal("partial unauthorized effect")
	}
	body := `{"kind":"simulation","version":"1.5.1-farm","request_id":"batch1","device_ids":["EVIYOS-VSIM01","` + native + `","EVIYOS-VSIM01"]}`
	w, result := simBatch(t, a, body)
	if w.Code != 200 || len(result.Results) != 2 || result.Results[0].State != "rejected" || result.Results[1].Task == nil {
		t.Fatal(w.Body.String())
	}
	w, retry := simBatch(t, a, body)
	if w.Code != 200 || retry.BatchID != result.BatchID || retry.Results[1].TaskID != result.Results[1].TaskID {
		t.Fatal("duplicate batch/task", w.Body.String())
	}
	w, _ = simBatch(t, a, strings.Replace(body, "1.5.1-farm", "1.5.2-farm", 1))
	if w.Code != 409 {
		t.Fatal("changed idempotency accepted")
	}
	if _, err := a.ota.activeTask(native); err == nil {
		t.Fatal("sim batch created native task")
	}
	if simVersionNewer("1.5.0-farm", "1.5.0-farm") || simVersionNewer("1.4.0-farm", "1.5.0-farm") || simVersionNewer("1.5.1-farm", "1.5.0") {
		t.Fatal("invalid sim version accepted")
	}
	if _, err := compareVersion("1.5.2-farm", "1.5.0"); err == nil {
		t.Fatal("native version checks weakened")
	}
}
func TestSimOTACorrelatedRebootAndOverview(t *testing.T) {
	a, _ := simTestAPI(t)
	id := "EVIYOS-VSIM04"
	now := time.Now().Unix()
	pct := 0
	task := OTATask{ID: "so-test", DeviceID: id, Kind: "simulation", FromVersion: "1.5.0-farm", TargetVersion: "1.5.1-farm", Status: "requested", BootSession: "session1", CreatedAt: now, UpdatedAt: now, ExpiresAt: now + 3600, Progress: &pct}
	if e := a.simOTA.save(task); e != nil {
		t.Fatal(e)
	}
	d := &DevConn{id: id, session: "session1", transport: "websocket", fw: "1.5.0-farm", lastHB: time.Now()}
	a.hub.mu.Lock()
	a.hub.devs[id] = d
	a.hub.mu.Unlock()
	send := func(conn *DevConn, event, ver string, pct float64) {
		a.simOTA.RecordEvent(conn, event, map[string]any{"task_id": task.ID, "ver": ver, "pct": pct})
	}
	send(&DevConn{id: id, session: "session1"}, "ota_done", task.TargetVersion, 100)
	send(d, "ota_done", "wrong", 100)
	send(d, "ota_progress", task.TargetVersion, 101)
	got, _ := a.simOTA.task(task.ID)
	if got.Status != "requested" {
		t.Fatal("uncorrelated event accepted")
	}
	send(d, "ota_progress", task.TargetVersion, 60)
	send(d, "ota_progress", task.TargetVersion, 40)
	got, _ = a.simOTA.task(task.ID)
	if *got.Progress != 60 {
		t.Fatal("progress went backwards")
	}
	send(d, "ota_done", task.TargetVersion, 100)
	got, _ = a.simOTA.task(task.ID)
	if got.Status != "reboot_pending" {
		t.Fatal("done did not wait for reboot")
	}
	a.simOTA.OnLogin(id, task.TargetVersion, "session1")
	got, _ = a.simOTA.task(task.ID)
	if got.Status == "succeeded" {
		t.Fatal("old session confirmed")
	}
	a.simOTA.OnLogin(id, "1.5.0-farm", "session2")
	got, _ = a.simOTA.task(task.ID)
	if got.Status == "succeeded" {
		t.Fatal("old version confirmed")
	}
	a.simOTA.OnLogin(id, task.TargetVersion, "session2")
	got, _ = a.simOTA.task(task.ID)
	if got.Status != "succeeded" || got.ActualVersion != task.TargetVersion {
		t.Fatal("new boot not confirmed", got)
	}
	send(d, "ota_fail", task.TargetVersion, 0)
	got, _ = a.simOTA.task(task.ID)
	if got.Status != "succeeded" {
		t.Fatal("late event overwrote terminal state")
	}
	a.hub.mu.Lock()
	delete(a.hub.devs, id)
	a.hub.mu.Unlock()
	r := httptest.NewRequest("GET", "/api/eviyos/ota/overview", nil)
	r.Header.Set("Authorization", "Bearer sim-token")
	w := httptest.NewRecorder()
	a.handleOTAOverview(w, r)
	var view struct {
		Devices []struct {
			DeviceID string   `json:"device_id"`
			Latest   *OTATask `json:"latest_task"`
		}
	}
	json.Unmarshal(w.Body.Bytes(), &view)
	if w.Code != 200 || len(view.Devices) != 4 {
		t.Fatal(w.Body.String())
	}
	for _, row := range view.Devices {
		if row.DeviceID == id && (row.Latest == nil || row.Latest.ID != task.ID) {
			t.Fatal("latest record missing")
		}
	}
	other, _ := a.store.CreateUser("other", "hash")
	a.store.CreateSession("other-token", other, time.Hour)
	r.Header.Set("Authorization", "Bearer other-token")
	w = httptest.NewRecorder()
	a.handleOTAOverview(w, r)
	if strings.Contains(w.Body.String(), id) {
		t.Fatal("overview leaked another user's device")
	}
}
