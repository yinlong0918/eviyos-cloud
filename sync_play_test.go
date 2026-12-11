package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func syncFixture(t *testing.T, mismatch bool) (*API, int64, []string, map[string]int64, *sync.Mutex) {
	t.Helper()
	store := testStore(t)
	uid, _ := store.CreateUser("owner", "hash")
	store.CreateSession("owner-token", uid, time.Hour)
	hub := NewHub(store)
	hub.mqttReady = true
	service, err := NewSyncService(store, hub)
	if err != nil {
		t.Fatal(err)
	}
	a := &API{store: store, hub: hub, syncPlay: service}
	ids := []string{"EVIYOS-001122334455", "EVIYOS-001122334456", "EVIYOS-001122334457", "EVIYOS-001122334458"}
	starts := map[string]int64{}
	lock := &sync.Mutex{}
	for n, id := range ids {
		store.RegisterDevice(id, "hash", "1.3.3", "")
		store.Bind(uid, id)
		store.saveMetadata(id, DeviceMetadata{Transport: "mqtt", Capabilities: []string{"sync_playback_v1"}})
		state := SyncDeviceStatus{State: "idle", File: "TEST 01.BIN", SHA256: strings.Repeat("a", 64), Frames: 300, FrameMS: 33, ClockReady: true, RTT: 40000}
		if mismatch && n == 1 {
			state.SHA256 = strings.Repeat("b", 64)
		}
		d := &DevConn{id: id, transport: "mqtt", session: "boot", fw: "1.3.3", lastHB: time.Now()}
		d.send = func(m *DevMsg) error {
			lock.Lock()
			var arg struct {
				SID   string `json:"sid"`
				Start int64  `json:"at_us"`
			}
			_ = json.Unmarshal([]byte(m.Arg), &arg)
			switch m.Cmd {
			case "sync_prepare":
				state.SID = arg.SID
				state.State = "preparing"
			case "sync_status":
				if state.State == "preparing" {
					state.State = "ready"
				}
			case "sync_commit":
				starts[id] = arg.Start
				state.State = "armed"
			case "sync_stop":
				if state.SID == arg.SID {
					state.State = "idle"
				}
			}
			raw, _ := json.Marshal(state)
			lock.Unlock()
			hub.mu.RLock()
			pending := hub.pending[m.ID]
			hub.mu.RUnlock()
			pending.ch <- DevMsg{ID: m.ID, OK: true, Out: string(raw)}
			return nil
		}
		hub.devs[id] = d
	}
	t.Cleanup(func() {
		service.mu.Lock()
		for _, v := range service.sessions {
			v.cancelled = true
		}
		service.mu.Unlock()
	})
	return a, uid, ids, starts, lock
}
func waitSync(t *testing.T, s *SyncService, id, state string) {
	t.Helper()
	until := time.Now().Add(4 * time.Second)
	for time.Now().Before(until) {
		s.mu.Lock()
		v := s.sessions[id]
		got, err := v.State, v.Error
		s.mu.Unlock()
		if got == state {
			return
		}
		if got == "failed" && state != "failed" {
			t.Fatalf("unexpected failure: %s", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("state did not reach", state)
}
func TestSyncIdenticalEpochAndStop(t *testing.T) {
	a, uid, ids, starts, mu := syncFixture(t, false)
	v, err := a.syncPlay.create(uid, ids, "TEST 01.BIN")
	if err != nil {
		t.Fatal(err)
	}
	waitSync(t, a.syncPlay, v.ID, "armed")
	mu.Lock()
	if starts[ids[0]] != starts[ids[1]] || starts[ids[0]] < serverTimeUS()+5000000 {
		t.Fatal("devices did not receive one future epoch", starts)
	}
	mu.Unlock()
	if _, err = a.syncPlay.create(uid, ids, "TEST 01.BIN"); err == nil {
		t.Fatal("active group overlap allowed")
	}
	req := httptest.NewRequest("POST", "/api/eviyos/sync-play/"+v.ID+"/stop", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer owner-token")
	w := httptest.NewRecorder()
	a.handleSyncPlay(w, req)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	waitSync(t, a.syncPlay, v.ID, "stopped")
}
func TestSyncRejectsMismatchedFile(t *testing.T) {
	a, uid, ids, starts, mu := syncFixture(t, true)
	v, err := a.syncPlay.create(uid, ids, "TEST 01.BIN")
	if err != nil {
		t.Fatal(err)
	}
	waitSync(t, a.syncPlay, v.ID, "failed")
	mu.Lock()
	defer mu.Unlock()
	if len(starts) != 0 {
		t.Fatal("mismatched group was committed")
	}
}
func TestSyncOwnershipCapabilityAndBoot(t *testing.T) {
	a, uid, ids, _, _ := syncFixture(t, false)
	if _, err := a.syncPlay.create(uid+100, ids, "TEST.BIN"); err == nil {
		t.Fatal("unowned group allowed")
	}
	if _, err := a.syncPlay.create(uid, []string{ids[0], ids[0]}, "TEST.BIN"); err == nil {
		t.Fatal("duplicate allowed")
	}
	if _, err := a.syncPlay.create(uid, ids, "../TEST.BIN"); err == nil {
		t.Fatal("path allowed")
	}
	m := a.hub.Metadata(ids[1])
	m.Capabilities = nil
	a.store.saveMetadata(ids[1], m)
	if _, err := a.syncPlay.create(uid, ids, "TEST.BIN"); err == nil {
		t.Fatal("old firmware allowed")
	}
	v := &SyncSession{ID: "test", UserID: uid, boots: map[string]string{ids[0]: "old"}}
	if _, err := a.syncPlay.command(v, ids[0], "sync_status", nil); err == nil {
		t.Fatal("changed device boot allowed")
	}
	r := httptest.NewRequest("POST", "/api/eviyos/sync-play", strings.NewReader(`{}`))
	w := httptest.NewRecorder()
	a.handleSyncPlay(w, r)
	if w.Code != 401 {
		t.Fatal("unauthenticated access allowed")
	}
}
func TestPhysicalVideoListPreservesNamesAndIgnoresTruncatedLine(t *testing.T) {
	files := parseVideoList("=== Video Files ===\r\n  1. TEST 01.BIN\r\n> 2. 09_FIRE.BIN\r\n  3. INCOMPLE\nError: output truncated")
	if len(files) != 2 || files[0]["name"] != "TEST 01.BIN" || files[1]["playing"] != true || files[0]["src"] != "sd" {
		t.Fatal(files)
	}
}

func TestSyncCancellationDuringPrepareAndRepeatedStop(t *testing.T) {
	a, uid, ids, _, _ := syncFixture(t, false)
	v, err := a.syncPlay.create(uid, ids, "TEST 01.BIN")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		r := httptest.NewRequest("POST", "/api/eviyos/sync-play/"+v.ID+"/stop", strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer owner-token")
		w := httptest.NewRecorder()
		a.handleSyncPlay(w, r)
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		waitSync(t, a.syncPlay, v.ID, "stopped")
	}
	a.syncPlay.mu.Lock()
	defer a.syncPlay.mu.Unlock()
	for _, d := range a.syncPlay.sessions[v.ID].Devices {
		if d.State != "idle" {
			t.Fatal("cancelled device left preparing", d)
		}
	}
}
