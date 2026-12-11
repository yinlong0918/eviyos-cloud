package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Keep scheduling and MQTT clock replies on the same monotonic server epoch.
var serverEpoch = time.Now()

func serverTimeUS() int64 { return serverEpoch.UnixMicro() + time.Since(serverEpoch).Microseconds() }

type SyncDeviceStatus struct {
	SID        string `json:"sid"`
	State      string `json:"state"`
	File       string `json:"file"`
	SHA256     string `json:"sha256"`
	Frames     int64  `json:"frames"`
	FrameMS    int64  `json:"frame_ms"`
	Frame      int64  `json:"frame"`
	Dropped    int64  `json:"dropped"`
	Bytes      int64  `json:"bytes"`
	Total      int64  `json:"total"`
	ClockReady bool   `json:"clock_ready"`
	RTT        int64  `json:"rtt_us"`
	ClockAge   int64  `json:"clock_age_ms"`
	Error      string `json:"error"`
}
type SyncSession struct {
	ID        string                      `json:"id"`
	UserID    int64                       `json:"-"`
	DeviceIDs []string                    `json:"device_ids"`
	File      string                      `json:"file"`
	State     string                      `json:"state"`
	StartUS   int64                       `json:"start_us"`
	UpdatedAt int64                       `json:"updated_at"`
	Error     string                      `json:"error"`
	Devices   map[string]SyncDeviceStatus `json:"devices"`
	boots     map[string]string
	cancelled bool
	done      chan struct{}
}
type SyncService struct {
	store    *Store
	hub      *Hub
	mu       sync.Mutex
	sessions map[string]*SyncSession
}

func NewSyncService(store *Store, hub *Hub) (*SyncService, error) {
	if _, err := store.db.Exec(`CREATE TABLE IF NOT EXISTS sync_play_sessions(id TEXT PRIMARY KEY,user_id INTEGER NOT NULL,payload TEXT NOT NULL,updated_at INTEGER NOT NULL)`); err != nil {
		return nil, err
	}
	s := &SyncService{store: store, hub: hub, sessions: map[string]*SyncSession{}}
	rows, err := store.db.Query(`SELECT id,user_id,payload FROM sync_play_sessions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, raw string
		var uid int64
		if rows.Scan(&id, &uid, &raw) != nil {
			continue
		}
		var v SyncSession
		if json.Unmarshal([]byte(raw), &v) == nil {
			v.UserID = uid
			v.cancelled = true
			if v.State != "stopped" && v.State != "failed" {
				v.State = "unknown"
				v.Error = "server restarted; devices may still be playing, stop or create a new session"
			}
			s.sessions[id] = &v
		}
	}
	return s, rows.Err()
}
func hasCapability(m DeviceMetadata, name string) bool {
	for _, c := range m.Capabilities {
		if c == name {
			return true
		}
	}
	return false
}
func (s *SyncService) persistLocked(v *SyncSession) {
	v.UpdatedAt = time.Now().Unix()
	raw, err := json.Marshal(v)
	if err == nil {
		_, err = s.store.db.Exec(`INSERT INTO sync_play_sessions(id,user_id,payload,updated_at) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET payload=excluded.payload,updated_at=excluded.updated_at`, v.ID, v.UserID, string(raw), v.UpdatedAt)
	}
	if err != nil {
		v.Error = "sync session persistence failed"
	}
}
func (s *SyncService) create(uid int64, ids []string, file string) (*SyncSession, error) {
	if len(ids) < 2 || len(ids) > 10 || len(file) == 0 || len([]byte(file)) > 31 || strings.ContainsAny(file, "/\\\r\n\x00") {
		return nil, errors.New("select 2–10 devices and an SD filename of at most 31 bytes")
	}
	seen := map[string]bool{}
	boots := map[string]string{}
	for _, id := range ids {
		if seen[id] || !s.store.IsBound(uid, id) {
			return nil, errors.New("duplicate or unbound device")
		}
		seen[id] = true
		m := s.hub.Metadata(id)
		if !s.hub.Online(id) || m.Transport != "mqtt" || m.Simulated || !hasCapability(m, "sync_playback_v1") {
			return nil, fmt.Errorf("%s requires online physical firmware 1.3.3 with sync_playback_v1", id)
		}
		s.hub.mu.RLock()
		if d := s.hub.devs[id]; d != nil {
			boots[id] = d.session
		}
		s.hub.mu.RUnlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.sessions {
		if v.State == "preparing" || v.State == "armed" || v.State == "playing" || v.State == "degraded" || v.State == "stopping" {
			for _, id := range v.DeviceIDs {
				if seen[id] {
					return nil, fmt.Errorf("%s already belongs to active sync session %s", id, v.ID)
				}
			}
		}
	}
	v := &SyncSession{ID: randHex(16), UserID: uid, DeviceIDs: append([]string{}, ids...), File: file, State: "preparing", Devices: map[string]SyncDeviceStatus{}, boots: boots, done: make(chan struct{})}
	s.sessions[v.ID] = v
	s.persistLocked(v)
	if v.Error != "" {
		delete(s.sessions, v.ID)
		return nil, errors.New(v.Error)
	}
	go s.run(v)
	copy := *v
	copy.Devices = map[string]SyncDeviceStatus{}
	return &copy, nil
}
func (s *SyncService) command(v *SyncSession, id, cmd string, arg any) (SyncDeviceStatus, error) {
	if !s.store.IsBound(v.UserID, id) {
		return SyncDeviceStatus{}, errors.New("device binding changed")
	}
	if v.boots != nil {
		s.hub.mu.RLock()
		d := s.hub.devs[id]
		same := d != nil && d.session == v.boots[id]
		s.hub.mu.RUnlock()
		if !same {
			return SyncDeviceStatus{}, errors.New("device session changed; restart sync playback")
		}
	}
	text := ""
	if arg != nil {
		b, e := json.Marshal(arg)
		if e != nil {
			return SyncDeviceStatus{}, e
		}
		text = string(b)
	}
	rsp, err := s.hub.SendCmd(id, cmd, text)
	if cmd != "sync_status" {
		out := rsp.Out
		if err != nil {
			out = err.Error()
		}
		s.store.LogCmd(id, v.UserID, cmd, text, err == nil && rsp.OK, out)
	}
	if err != nil {
		return SyncDeviceStatus{}, err
	}
	if !rsp.OK {
		return SyncDeviceStatus{}, errors.New(rsp.Out)
	}
	var status SyncDeviceStatus
	if json.Unmarshal([]byte(strings.TrimSpace(rsp.Out)), &status) != nil {
		return status, errors.New("invalid sync status reply")
	}
	if status.SID != v.ID {
		return status, errors.New("device left sync session")
	}
	s.mu.Lock()
	v.Devices[id] = status
	s.persistLocked(v)
	s.mu.Unlock()
	if status.Error != "" {
		return status, errors.New(status.Error)
	}
	return status, nil
}
func (s *SyncService) parallel(v *SyncSession, fn func(string) error) error {
	var wg sync.WaitGroup
	var mu sync.Mutex
	errs := []string{}
	for _, id := range v.DeviceIDs {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if err := fn(id); err != nil {
				mu.Lock()
				errs = append(errs, id+": "+err.Error())
				mu.Unlock()
			}
		}(id)
	}
	wg.Wait()
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}
func (s *SyncService) cancelled(v *SyncSession) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return v.cancelled
}
func (s *SyncService) phase(v *SyncSession, state, err string) {
	s.mu.Lock()
	v.State = state
	v.Error = err
	s.persistLocked(v)
	s.mu.Unlock()
}
func (s *SyncService) stopDevices(v *SyncSession) error {
	return s.parallel(v, func(id string) error {
		var err error
		for i := 0; i < 3; i++ {
			_, err = s.command(v, id, "sync_stop", map[string]any{"sid": v.ID})
			if err == nil {
				return nil
			}
			if !strings.Contains(err.Error(), "busy") {
				break
			}
			time.Sleep(time.Second)
		}
		return err
	})
}
func (s *SyncService) run(v *SyncSession) {
	defer func() {
		if s.cancelled(v) {
			s.phase(v, "stopping", "")
			err := s.stopDevices(v)
			state, msg := "stopped", ""
			if err != nil {
				state = "degraded"
				msg = "stop incomplete: " + err.Error()
			}
			s.phase(v, state, msg)
		}
		close(v.done)
	}()
	fail := func(err error) {
		if s.cancelled(v) {
			return
		}
		s.phase(v, "stopping", err.Error())
		stopErr := s.stopDevices(v)
		message := err.Error()
		if stopErr != nil {
			message += "; stop incomplete: " + stopErr.Error()
		}
		s.phase(v, "failed", message)
	}
	if err := s.parallel(v, func(id string) error {
		_, e := s.command(v, id, "sync_prepare", map[string]any{"sid": v.ID, "file": v.File})
		return e
	}); err != nil {
		fail(err)
		return
	}
	deadline := time.Now().Add(120 * time.Second)
	for {
		if s.cancelled(v) {
			fail(errors.New("cancelled during preparation"))
			return
		}
		allReady := true
		var mu sync.Mutex
		err := s.parallel(v, func(id string) error {
			st, e := s.command(v, id, "sync_status", nil)
			if e != nil {
				return e
			}
			if st.State != "ready" || !st.ClockReady {
				mu.Lock()
				allReady = false
				mu.Unlock()
			}
			return nil
		})
		if err != nil {
			fail(err)
			return
		}
		if allReady {
			break
		}
		if time.Now().After(deadline) {
			fail(errors.New("prepare or clock timeout"))
			return
		}
		time.Sleep(time.Second)
	}
	s.mu.Lock()
	first := v.Devices[v.DeviceIDs[0]]
	match := len(first.SHA256) == 64 && first.Frames > 0 && first.FrameMS > 0
	for _, id := range v.DeviceIDs {
		d := v.Devices[id]
		if d.SHA256 != first.SHA256 || d.Frames != first.Frames || d.FrameMS != first.FrameMS {
			match = false
		}
	}
	s.mu.Unlock()
	if !match {
		fail(errors.New("SD files differ (SHA256/frames/frame interval)"))
		return
	}
	if s.cancelled(v) {
		fail(errors.New("cancelled before commit"))
		return
	}
	start := serverTimeUS() + 10000000
	s.mu.Lock()
	v.StartUS = start
	s.mu.Unlock()
	if err := s.parallel(v, func(id string) error {
		st, e := s.command(v, id, "sync_commit", map[string]any{"sid": v.ID, "at_us": start})
		if e == nil && st.State != "armed" {
			return errors.New("device did not arm")
		}
		return e
	}); err != nil {
		fail(err)
		return
	}
	if serverTimeUS() > start-2000000 {
		fail(errors.New("commit acknowledgements arrived too late"))
		return
	}
	s.phase(v, "armed", "")
	for !s.cancelled(v) {
		time.Sleep(3 * time.Second)
		if s.cancelled(v) {
			break
		}
		err := s.parallel(v, func(id string) error {
			st, e := s.command(v, id, "sync_status", nil)
			if e == nil && st.State != "armed" && st.State != "playing" {
				e = errors.New("device stopped or local playback changed")
			}
			return e
		})
		if s.cancelled(v) {
			break
		}
		if err != nil {
			s.phase(v, "degraded", err.Error())
			continue
		}
		state := "armed"
		if serverTimeUS() >= start {
			state = "playing"
		}
		s.mu.Lock()
		fresh := true
		for _, st := range v.Devices {
			if !st.ClockReady {
				fresh = false
			}
		}
		s.mu.Unlock()
		message := ""
		if !fresh {
			state = "degraded"
			message = "clock calibration stale; local timeline continues"
		}
		s.phase(v, state, message)
	}
}
func (a *API) handleSyncPlay(w http.ResponseWriter, r *http.Request) {
	uid, _, ok := a.auth(r)
	if !ok {
		writeErr(w, 401, "auth required")
		return
	}
	s := a.syncPlay
	if s == nil {
		writeErr(w, 503, "sync service unavailable")
		return
	}
	if r.URL.Path == "/api/eviyos/sync-play" {
		if r.Method != "POST" {
			writeErr(w, 405, "POST required")
			return
		}
		var in struct {
			DeviceIDs []string `json:"device_ids"`
			File      string   `json:"file"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil {
			writeErr(w, 400, "invalid sync request")
			return
		}
		v, err := s.create(uid, in.DeviceIDs, in.File)
		if err != nil {
			writeErr(w, 422, err.Error())
			return
		}
		writeJSON(w, 202, map[string]any{"ok": true, "session": v})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/eviyos/sync-play/"), "/")
	if len(parts) < 1 || len(parts) > 2 {
		writeErr(w, 404, "invalid sync session path")
		return
	}
	s.mu.Lock()
	v := s.sessions[parts[0]]
	if v == nil || v.UserID != uid {
		s.mu.Unlock()
		writeErr(w, 404, "sync session not found")
		return
	}
	for _, id := range v.DeviceIDs {
		if !s.store.IsBound(uid, id) {
			s.mu.Unlock()
			writeErr(w, 403, "device no longer bound")
			return
		}
	}
	if len(parts) == 2 {
		if parts[1] != "stop" || r.Method != "POST" {
			s.mu.Unlock()
			writeErr(w, 405, "POST stop required")
			return
		}
		v.cancelled = true
		done := v.done
		alreadyDone := false
		if done != nil {
			select {
			case <-done:
				alreadyDone = true
			default:
			}
		}
		s.mu.Unlock()
		s.phase(v, "stopping", "")
		if done != nil && !alreadyDone {
			select {
			case <-done:
			case <-time.After(25 * time.Second):
			}
		} else {
			err := s.stopDevices(v)
			state, msg := "stopped", ""
			if err != nil {
				state = "degraded"
				msg = "stop incomplete: " + err.Error()
			}
			s.phase(v, state, msg)
		}
	} else {
		if r.Method != "GET" {
			s.mu.Unlock()
			writeErr(w, 405, "GET required")
			return
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	raw, err := json.Marshal(map[string]any{"ok": true, "session": v})
	s.mu.Unlock()
	if err != nil {
		writeErr(w, 500, "encode failed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(raw)
}
