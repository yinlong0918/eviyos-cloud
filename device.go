package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	heartbeatTimeout = 90 * time.Second
	cmdTimeout       = 15 * time.Second
	bindCodeTTL      = 1800 // seconds; generous for dev, tighten in prod
	wsWriteTimeout   = 10 * time.Second
)

var upgrader = websocket.Upgrader{
	CheckOrigin:     func(r *http.Request) bool { return true },
	ReadBufferSize:  64 * 1024,
	WriteBufferSize: 64 * 1024,
}

// DevConn is one live device websocket.
type DevConn struct {
	transport    string
	session      string
	send         func(*DevMsg) error
	issuedSecret string
	uptime       int64
	uptimeAt     time.Time

	id     string
	conn   *websocket.Conn
	wmu    sync.Mutex
	vmu    sync.Mutex // serializes multi-frame transfers (video push / stream frames)
	fw     string
	lastHB time.Time
	hb     *DevMsg
	pull   *pullSession
}

// pullSession = one in-flight device->cloud file pull (video_pull flow):
// server sends video_pull{name,id} -> device replies video_pull_start, N binary
// frames, video_pull_end. Guarded by h.mu.
type pullSession struct {
	id       string
	expected int
	buf      bytes.Buffer
	done     chan error
	tick     chan struct{} // progress signal: one send per received frame
}

type pendingCmd struct {
	device *DevConn
	ch     chan DevMsg
}
type Hub struct {
	simOTA    *SimOTAService
	media     *MediaService
	ota       *OTAService
	mqttReady bool

	mu       sync.RWMutex
	devs     map[string]*DevConn
	pending  map[string]pendingCmd
	pushProg map[string]*pushState
	store    *Store
}

func NewHub(store *Store) *Hub {
	h := &Hub{devs: map[string]*DevConn{}, pending: map[string]pendingCmd{}, store: store}
	go h.sweeper()
	return h
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func sha256hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (h *Hub) sweeper() {
	for range time.Tick(time.Second) {
		h.mu.Lock()
		for id, d := range h.devs {
			timeout := heartbeatTimeout
			if d.transport == "mqtt" {
				timeout = 30 * time.Second
				if !h.mqttReady {
					continue
				}
			}
			if time.Since(d.lastHB) > timeout {
				log.Printf("[hub] %s heartbeat timeout, dropping", id)
				d.close()
				delete(h.devs, id)
			}
		}
		h.mu.Unlock()
	}
}

func (h *Hub) Online(id string) bool {
	h.mu.RLock()
	d, ok := h.devs[id]
	online := ok && (d.transport != "mqtt" || (h.mqttReady && time.Since(d.lastHB) <= 30*time.Second))
	h.mu.RUnlock()
	return online
}

func (h *Hub) Live(id string) (fw string, lastHB time.Time, hb *DevMsg, online bool) {
	h.mu.RLock()
	d, ok := h.devs[id]
	defer h.mu.RUnlock()
	if !ok {
		return "", time.Time{}, nil, false
	}
	return d.fw, d.lastHB, d.hb, d.transport != "mqtt" || (h.mqttReady && time.Since(d.lastHB) <= 30*time.Second)
}

func (d *DevConn) close() {
	if d.conn != nil {
		d.conn.Close()
	}
}
func (d *DevConn) writeJSON(m *DevMsg) error {
	if d.send != nil {
		return d.send(m)
	}

	d.wmu.Lock()
	defer d.wmu.Unlock()
	d.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	err := d.conn.WriteJSON(m)
	if err != nil {
		log.Printf("[hub] %s write err: %v", d.id, err)
	}
	return err
}

func (d *DevConn) writeBinary(b []byte) error {
	if d.transport == "mqtt" {
		return errors.New("unsupported by physical firmware")
	}

	d.wmu.Lock()
	defer d.wmu.Unlock()
	d.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	err := d.conn.WriteMessage(websocket.BinaryMessage, b)
	if err != nil {
		log.Printf("[hub] %s write err: %v", d.id, err)
	}
	return err
}

// drop removes a dead conn from the hub so callers stop waiting on it.
func (h *Hub) drop(d *DevConn) {
	h.mu.Lock()
	if h.devs[d.id] == d {
		delete(h.devs, d.id)
	}
	if p := d.pull; p != nil {
		d.pull = nil
		p.done <- errors.New("device disconnected")
	}
	h.mu.Unlock()
	d.close()
	h.store.LogEvent(d.id, "offline", "write failure")
	log.Printf("[hub] %s dropped (write failure)", d.id)
}

// SendCmd forwards a firmware text command and waits for the rsp.
func (h *Hub) SendCmd(deviceID, cmd, arg string) (DevMsg, error) {
	return h.sendCmdID(deviceID, cmd, arg, "c"+randHex(6))
}
func (h *Hub) sendCmdID(deviceID, cmd, arg, id string) (DevMsg, error) {
	h.mu.RLock()
	d, ok := h.devs[deviceID]
	h.mu.RUnlock()
	if !ok || !h.Online(deviceID) {
		return DevMsg{}, errors.New("device offline or transport unavailable")
	}
	ch := make(chan DevMsg, 1)
	h.mu.Lock()
	h.pending[id] = pendingCmd{device: d, ch: ch}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
	}()
	if err := d.writeJSON(&DevMsg{Type: "cmd", ID: id, Cmd: cmd, Arg: arg}); err != nil {
		h.drop(d)
		return DevMsg{}, errors.New("device offline (link lost)")
	}
	select {
	case rsp := <-ch:
		return rsp, nil
	case <-time.After(cmdTimeout):
		return DevMsg{}, errors.New("device response timeout")
	}
}

// RelayDraw pushes a batch of raster ops to the device.
func (h *Hub) RelayDraw(deviceID string, ops []DrawOp) error {
	h.mu.RLock()
	d, ok := h.devs[deviceID]
	h.mu.RUnlock()
	if !ok {
		return errors.New("device offline")
	}
	if d.transport == "mqtt" {
		return errors.New("unsupported by physical firmware; use text commands or ota_check")
	}
	if err := d.writeJSON(&DevMsg{Type: "draw", Ops: ops}); err != nil {
		h.drop(d)
		return errors.New("device offline (link lost)")
	}
	return nil
}

// RelayOTA asks the device to download & apply firmware manifest ver.
func (h *Hub) RelayOTA(deviceID, ver string) error {
	h.mu.RLock()
	d, ok := h.devs[deviceID]
	h.mu.RUnlock()
	if !ok {
		return errors.New("device offline")
	}
	if d.transport == "mqtt" {
		return errors.New("unsupported by physical firmware; use text commands or ota_check")
	}
	if err := d.writeJSON(&DevMsg{Type: "ota", Ver: ver, URL: "/fw/" + ver + ".json"}); err != nil {
		h.drop(d)
		return errors.New("device offline (link lost)")
	}
	return nil
}

// RelayKeystone pushes projection distortion-correction params.
func (h *Hub) RelayKeystone(deviceID string, ks *Keystone) error {
	h.mu.RLock()
	d, ok := h.devs[deviceID]
	h.mu.RUnlock()
	if !ok {
		return errors.New("device offline")
	}
	if d.transport == "mqtt" {
		return errors.New("unsupported by physical firmware; use text commands or ota_check")
	}
	if err := d.writeJSON(&DevMsg{Type: "keystone", KS: ks}); err != nil {
		h.drop(d)
		return errors.New("device offline (link lost)")
	}
	return nil
}

// pushState = in-flight video push progress per device.
type pushState struct {
	Name  string `json:"name"`
	Sent  int    `json:"sent"`
	Total int    `json:"total"`
	Done  bool   `json:"done"`
	Err   string `json:"err,omitempty"`
}

// PushProgress returns the last/current video push state for a device.
func (h *Hub) PushProgress(deviceID string) *pushState {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.pushProg[deviceID]
}

// RelayVideo pushes a stored video file to the device:
// video_start (meta) → N binary 25600B frames → video_end.
func (h *Hub) RelayVideo(deviceID, name string, fps int, frames [][]byte) error {
	h.mu.RLock()
	d, ok := h.devs[deviceID]
	h.mu.RUnlock()
	if !ok {
		return errors.New("device offline")
	}
	if d.transport == "mqtt" {
		return errors.New("unsupported by physical firmware; use text commands or ota_check")
	}
	st := &pushState{Name: name, Total: len(frames)}
	h.mu.Lock()
	if h.pushProg == nil {
		h.pushProg = map[string]*pushState{}
	}
	h.pushProg[deviceID] = st
	h.mu.Unlock()
	d.vmu.Lock()
	defer d.vmu.Unlock()
	fin := func(err error) error {
		h.mu.Lock()
		st.Done = true
		if err != nil {
			st.Err = err.Error()
		}
		h.mu.Unlock()
		return err
	}
	fail := func(err error) error {
		h.drop(d)
		return fin(errors.New("device offline (link lost)"))
	}
	if err := d.writeJSON(&DevMsg{Type: "video_start", Name: name, Frames: len(frames), FPS: fps}); err != nil {
		return fail(err)
	}
	for _, f := range frames {
		if err := d.writeBinary(f); err != nil {
			return fail(err)
		}
		h.mu.Lock()
		st.Sent++
		h.mu.Unlock()
	}
	if err := d.writeJSON(&DevMsg{Type: "video_end", Name: name}); err != nil {
		return fail(err)
	}
	return fin(nil)
}

// RelayWifi sends an ordered WiFi AP list to the device (tries in sequence).
func (h *Hub) RelayWifi(deviceID string, aps []WifiAP) error {
	h.mu.RLock()
	d, ok := h.devs[deviceID]
	h.mu.RUnlock()
	if !ok || !h.Online(deviceID) {
		return errors.New("device offline or transport unavailable")
	}
	if d.transport == "mqtt" {
		return errors.New("wifi provisioning not supported by physical firmware yet")
	}
	if err := d.writeJSON(&DevMsg{Type: "wifi", APs: aps}); err != nil {
		h.drop(d)
		return errors.New("device offline (link lost)")
	}
	return nil
}

// RelayFrame pushes a raw 25600-byte display frame (binary WS message).
func (h *Hub) RelayFrame(deviceID string, frame []byte) error {
	h.mu.RLock()
	d, ok := h.devs[deviceID]
	h.mu.RUnlock()
	if !ok {
		return errors.New("device offline")
	}
	if d.transport == "mqtt" {
		return errors.New("unsupported by physical firmware; use text commands or ota_check")
	}
	d.vmu.Lock()
	defer d.vmu.Unlock()
	if err := d.writeBinary(frame); err != nil {
		h.drop(d)
		return errors.New("device offline (link lost)")
	}
	return nil
}

// NotifyBound tells the device a user bound/unbound it.
func (h *Hub) NotifyBound(deviceID, user string, bound bool) {
	h.mu.RLock()
	d, ok := h.devs[deviceID]
	h.mu.RUnlock()
	if !ok {
		return
	}
	t := "bound"
	if !bound {
		t = "unbound"
	}
	d.writeJSON(&DevMsg{Type: t, User: user})
}

// ---- websocket endpoint ----

func (h *Hub) ServeDeviceWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	d := &DevConn{conn: conn, transport: "websocket", lastHB: time.Now()}

	// First message must be login.
	var m DevMsg
	conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	if err := conn.ReadJSON(&m); err != nil || m.Type != "login" || m.DeviceID == "" {
		conn.WriteJSON(&DevMsg{Type: "login_err", Error: "first message must be login"})
		conn.Close()
		return
	}
	d.id = m.DeviceID
	d.session = randHex(12)
	if sessionID.MatchString(m.Session) {
		d.session = m.Session
	}
	d.fw = m.FW

	if !h.store.DeviceExists(d.id) {
		// Auto-provision: issue a secret the device persists (like NVS).
		secret := randHex(16)
		if err := h.store.RegisterDevice(d.id, sha256hex(secret), m.FW, r.RemoteAddr); err != nil {
			conn.WriteJSON(&DevMsg{Type: "login_err", Error: "register failed"})
			conn.Close()
			return
		}
		d.writeJSON(&DevMsg{Type: "login_ok", Secret: secret, Bound: false})
		log.Printf("[hub] %s registered (new secret issued)", d.id)
	} else if m.FactoryReset {
		// Dev convenience: wipe stored secret and re-issue (like NVS erase).
		// TODO(prod): remove — physical devices must keep their NVS secret.
		secret := randHex(16)
		if err := h.store.UpdateDeviceSecret(d.id, sha256hex(secret)); err != nil {
			conn.WriteJSON(&DevMsg{Type: "login_err", Error: "reset failed"})
			conn.Close()
			return
		}
		d.writeJSON(&DevMsg{Type: "login_ok", Secret: secret, Bound: h.store.DeviceBound(d.id)})
		log.Printf("[hub] %s factory reset (new secret issued)", d.id)
	} else {
		if m.Secret == "" {
			conn.WriteJSON(&DevMsg{Type: "login_err", Error: "secret_required"})
			conn.Close()
			return
		}
		hash, err := h.store.DeviceSecretHash(d.id)
		if err != nil || hash != sha256hex(m.Secret) {
			conn.WriteJSON(&DevMsg{Type: "login_err", Error: "bad_secret"})
			conn.Close()
			return
		}
		d.writeJSON(&DevMsg{Type: "login_ok", Bound: h.store.DeviceBound(d.id)})
	}
	h.store.TouchDevice(d.id, d.fw, r.RemoteAddr)
	h.store.LogEvent(d.id, "login", `{"fw":"`+d.fw+`"}`)

	h.mu.Lock()
	if old := h.devs[d.id]; old != nil {
		old.close()
	}
	h.devs[d.id] = d
	h.mu.Unlock()
	log.Printf("[hub] %s online (fw=%s)", d.id, d.fw)
	if h.simOTA != nil && simulationID(d.id) {
		meta := h.store.metadata(d.id)
		meta.Transport = "websocket"
		meta.Simulated = true
		_ = h.store.saveMetadata(d.id, meta)
		h.simOTA.OnLogin(d.id, d.fw, d.session)
	}

	defer func() {
		h.mu.Lock()
		stillCurrent := h.devs[d.id] == d
		if stillCurrent {
			delete(h.devs, d.id)
		}
		if p := d.pull; p != nil {
			d.pull = nil
			p.done <- errors.New("device disconnected")
		}
		h.mu.Unlock()
		if stillCurrent {
			h.store.LogEvent(d.id, "offline", "")
			log.Printf("[hub] %s offline", d.id)
		}
		conn.Close()
	}()

	conn.SetReadDeadline(time.Now().Add(heartbeatTimeout))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(heartbeatTimeout))
		return nil
	})
	go func() { // ws-level keepalive
		for range time.Tick(30 * time.Second) {
			d.wmu.Lock()
			conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout)) // else ping inherits a stale deadline
			err := conn.WriteMessage(websocket.PingMessage, nil)
			d.wmu.Unlock()
			if err != nil {
				return
			}
		}
	}()

	for {
		mt, raw, err := conn.ReadMessage()
		if err != nil {
			log.Printf("[hub] %s read err: %v", d.id, err)
			return
		}
		conn.SetReadDeadline(time.Now().Add(heartbeatTimeout)) // any inbound frame proves liveness
		if mt == websocket.BinaryMessage {
			h.mu.Lock()
			if d.pull != nil {
				// cap at the declared frame count: stray frames from a stale
				// device-side send loop must not corrupt the pulled file
				if d.pull.expected <= 0 || d.pull.buf.Len() < d.pull.expected*25600 {
					d.pull.buf.Write(raw)
				}
				select {
				case d.pull.tick <- struct{}{}:
				default:
				}
			}
			h.mu.Unlock()
			continue
		}
		var msg DevMsg
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		msg.DeviceID = d.id // never trust client-supplied id after login
		h.mu.Lock()
		d.lastHB = time.Now() // any inbound message proves liveness
		h.mu.Unlock()
		switch msg.Type {
		case "heartbeat":
			hb := msg
			h.mu.Lock()
			d.hb = &hb
			h.mu.Unlock()
			h.store.LogHeartbeat(&msg)
		case "rsp":
			h.mu.RLock()
			pending := h.pending[msg.ID]
			h.mu.RUnlock()
			if pending.ch != nil && pending.device == d {
				select {
				case pending.ch <- msg:
				default:
				}
			}
		case "bind_req":
			code := randCode()
			h.store.SaveBindCode(code, d.id, bindCodeTTL)
			d.writeJSON(&DevMsg{Type: "bind_code", Code: code, TTL: bindCodeTTL})
			h.store.LogEvent(d.id, "bind_code_issued", "")
		case "event":
			if h.simOTA != nil {
				h.simOTA.RecordEvent(d, msg.Event, msg.Data)
			}
			data, _ := json.Marshal(msg.Data)
			h.store.LogEvent(d.id, msg.Event, string(data))
		case "video_pull_start":
			h.mu.Lock()
			if d.pull != nil && d.pull.id == msg.ID {
				d.pull.expected = msg.Frames
			}
			h.mu.Unlock()
		case "video_pull_end":
			h.mu.Lock()
			if p := d.pull; p != nil && p.id == msg.ID {
				d.pull = nil
				if msg.Error != "" {
					p.done <- errors.New(msg.Error)
				} else {
					p.done <- nil
				}
			}
			h.mu.Unlock()
		}
	}
}

// PullVideo downloads a video file from a device: sends video_pull{name,id},
// collects the binary frames the device streams back, resolves on video_pull_end.
// WS transport only; real devices without firmware support will reply with an
// error in video_pull_end.
func (h *Hub) PullVideo(ctx context.Context, deviceID, name string) ([]byte, string, error) {
	h.mu.RLock()
	d, ok := h.devs[deviceID]
	h.mu.RUnlock()
	if !ok || !h.Online(deviceID) {
		return nil, name, errors.New("device offline or transport unavailable")
	}
	if d.transport != "websocket" {
		return nil, name, errors.New("pull not supported on this transport")
	}
	p := &pullSession{id: "p" + randHex(6), done: make(chan error, 1), tick: make(chan struct{}, 1)}
	h.mu.Lock()
	if d.pull != nil {
		h.mu.Unlock()
		return nil, name, errors.New("another pull already in progress")
	}
	d.pull = p
	h.mu.Unlock()
	if err := d.writeJSON(&DevMsg{Type: "video_pull", ID: p.id, Name: name}); err != nil {
		h.mu.Lock()
		d.pull = nil
		h.mu.Unlock()
		h.drop(d)
		return nil, name, errors.New("device offline (link lost)")
	}
	// Idle timeout: the deadline resets on every received frame, so large
	// files over slow links keep going as long as progress is being made.
	idle := time.NewTimer(90 * time.Second)
	defer idle.Stop()
	for {
		select {
		case err := <-p.done:
			if err != nil {
				return nil, name, err
			}
			return p.buf.Bytes(), name, nil
		case <-p.tick:
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(90 * time.Second)
		case <-idle.C:
			h.mu.Lock()
			if d.pull == p {
				d.pull = nil
			}
			h.mu.Unlock()
			return nil, name, fmt.Errorf("pull stalled at %d bytes", p.buf.Len())
		case <-ctx.Done(): // HTTP client went away — free the session so the next pull isn't blocked
			h.mu.Lock()
			if d.pull == p {
				d.pull = nil
			}
			h.mu.Unlock()
			return nil, name, ctx.Err()
		}
	}
}

func randCode() string {
	b := make([]byte, 4)
	rand.Read(b)
	return fmt.Sprintf("%06d", binary.BigEndian.Uint32(b)%1000000)
}
