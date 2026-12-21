package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	liveWidth  = 320
	liveHeight = 80
	liveSize   = liveWidth * liveHeight
	liveHeader = 16
)

type liveFrame struct {
	seq    uint32
	pixels [liveSize]byte
}

// All operations carry final pixels. Coalescing intermediate updates never
// drops the ends of strokes or relies on identical fonts on the ESP32.
func (f *liveFrame) apply(p []byte) bool {
	if len(p) < liveHeader || string(p[:3]) != "EL\x01" || p[3] < 1 || p[3] > 8 {
		return false
	}
	seq := binary.BigEndian.Uint32(p[4:])
	u := func(i int) int { return int(binary.BigEndian.Uint16(p[i:])) }
	x, y, w, h := u(8), u(10), u(12), u(14)
	if seq != f.seq+1 || seq == 0 || w == 0 || h == 0 || x+w > liveWidth || y+h > liveHeight || len(p) != liveHeader+w*h {
		return false
	}
	if (f.seq == 0 || p[3] == 8) && w*h != liveSize {
		return false
	}
	for r := 0; r < h; r++ {
		copy(f.pixels[(y+r)*liveWidth+x:], p[liveHeader+r*w:liveHeader+(r+1)*w])
	}
	f.seq = seq
	return true
}

func (f *liveFrame) packet(prev *liveFrame) []byte {
	x, y, end, bottom := 0, 0, liveWidth, liveHeight
	if prev.seq > 0 {
		x, y, end, bottom = liveWidth, liveHeight, 0, 0
		for i, v := range f.pixels {
			if prev.pixels[i] == v {
				continue
			}
			col, row := i%liveWidth, i/liveWidth
			x = min(x, col)
			end = max(end, col+1)
			y = min(y, row)
			bottom = max(bottom, row+1)
		}
		if end == 0 {
			x, y, end, bottom = 0, 0, 1, 1
		}
	}
	w, h := end-x, bottom-y
	p := make([]byte, liveHeader+w*h)
	copy(p, "EL\x01\x07")
	if w*h == liveSize {
		p[3] = 8
	}
	binary.BigEndian.PutUint32(p[4:], f.seq)
	for i, n := range []int{x, y, w, h} {
		binary.BigEndian.PutUint16(p[8+2*i:], uint16(n))
	}
	for r := 0; r < h; r++ {
		i := (y+r)*liveWidth + x
		copy(p[liveHeader+r*w:], f.pixels[i:i+w])
	}
	return p
}

type liveBoard struct {
	mu      sync.Mutex
	frame   liveFrame
	done    chan struct{}
	cancel  chan string
	reports chan liveReport
}
type liveReport struct {
	Type  string `json:"type"`
	ID    string `json:"device_id,omitempty"`
	State string `json:"state"`
	Seq   uint32 `json:"seq,omitempty"`
}

func (b *liveBoard) report(id, state string, seq uint32) {
	select {
	case b.reports <- liveReport{"live_status", id, state, seq}:
	default:
	}
}

type liveSlot struct {
	board    *liveBoard
	conn     *websocket.Conn
	nextWake time.Time
}
type liveService struct {
	hub   *Hub
	mu    sync.Mutex
	slots map[string]*liveSlot
}

func registerLive(mux *http.ServeMux, h *Hub) {
	s := &liveService{hub: h, slots: make(map[string]*liveSlot)}
	mux.HandleFunc("/ws/live/client", s.client)
	mux.HandleFunc("/ws/live/device", s.device)
}

var liveUpgrade = websocket.Upgrader{
	HandshakeTimeout: 5 * time.Second, WriteBufferSize: liveSize + 64,
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		return origin == "" || origin == "http://de.genlyn.com:6035" || origin == "https://de.genlyn.com" ||
			origin == "http://127.0.0.1:6035" || origin == "http://localhost:6035"
	},
}

func liveWrite(c *websocket.Conn, kind int, data []byte) error {
	c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return c.WriteMessage(kind, data)
}
func liveJSON(c *websocket.Conn, v any) error {
	data, _ := json.Marshal(v)
	return liveWrite(c, websocket.TextMessage, data)
}

func (s *liveService) eligible(uid int64, id string) bool {
	if !physicalID.MatchString(id) || !s.hub.store.IsBound(uid, id) || !s.hub.Online(id) {
		return false
	}
	m := s.hub.Metadata(id)
	return m.Transport == "mqtt" && !m.Simulated && hasCapability(m, "live_ws_v1")
}
func (s *liveService) reserve(ids []string, b *liveBoard) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if s.slots[id] != nil {
			return false
		}
	}
	for _, id := range ids {
		s.slots[id] = &liveSlot{board: b}
	}
	return true
}
func (s *liveService) release(ids []string, b *liveBoard) {
	close(b.done)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if slot := s.slots[id]; slot != nil && slot.board == b {
			delete(s.slots, id)
		}
	}
}

// Ask the existing MQTT session to dial out only while a board is open.
func (s *liveService) wake(id string, b *liveBoard) {
	s.mu.Lock()
	slot := s.slots[id]
	if slot == nil || slot.board != b || slot.conn != nil || time.Now().Before(slot.nextWake) {
		s.mu.Unlock()
		return
	}
	slot.nextWake = time.Now().Add(10 * time.Second)
	s.mu.Unlock()
	go func() {
		select {
		case <-b.done:
			return
		default:
		}
		s.hub.mu.RLock()
		d := s.hub.devs[id]
		s.hub.mu.RUnlock()
		if d == nil || d.transport != "mqtt" || d.send == nil || d.send(&DevMsg{Type: "cmd", ID: "l" + randHex(8), Cmd: "live_open"}) != nil {
			b.report(id, "wake_failed", 0)
		}
	}()
}

func (s *liveService) client(w http.ResponseWriter, r *http.Request) {
	c, err := liveUpgrade.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	c.SetReadLimit(4096)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var hello struct {
		Type, Token string
		IDs         []string `json:"device_ids"`
	}
	if c.ReadJSON(&hello) != nil || hello.Type != "live_start" || len(hello.IDs) < 1 || len(hello.IDs) > 8 {
		return
	}
	uid, ok := s.hub.store.SessionUser(hello.Token)
	seen := map[string]bool{}
	for _, id := range hello.IDs {
		if !ok || seen[id] || !s.eligible(uid, id) {
			liveJSON(c, liveReport{Type: "error", State: "unavailable"})
			return
		}
		seen[id] = true
	}
	b := &liveBoard{done: make(chan struct{}), cancel: make(chan string, 1), reports: make(chan liveReport, 128)}
	if !s.reserve(hello.IDs, b) {
		liveJSON(c, liveReport{Type: "error", State: "busy"})
		return
	}
	defer s.release(hello.IDs, b)
	if liveJSON(c, liveReport{Type: "live_start", State: "ready"}) != nil {
		return
	}
	for _, id := range hello.IDs {
		s.wake(id, b)
	}
	c.SetReadLimit(liveHeader + liveSize)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		reset := time.Now()
		count := 0
		for {
			c.SetReadDeadline(time.Now().Add(12 * time.Second))
			kind, p, err := c.ReadMessage()
			if err != nil {
				return
			}
			if time.Since(reset) >= time.Second {
				reset = time.Now()
				count = 0
			}
			count++
			if count > 65 {
				return
			}
			if kind == websocket.TextMessage {
				var ctl struct{ Type string }
				if json.Unmarshal(p, &ctl) != nil || ctl.Type != "ping" {
					return
				}
				b.report("", "pong", 0)
				continue
			}
			b.mu.Lock()
			valid := b.frame.apply(p)
			b.mu.Unlock()
			if !valid {
				return
			}
		}
	}()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-stopped:
			return
		case id := <-b.cancel:
			liveJSON(c, liveReport{Type: "error", State: "device_stop", ID: id})
			return
		case m := <-b.reports:
			if liveJSON(c, m) != nil {
				return
			}
		case <-tick.C:
			current, ok := s.hub.store.SessionUser(hello.Token)
			if !ok || current != uid {
				return
			}
			for _, id := range hello.IDs {
				if !s.eligible(uid, id) {
					liveJSON(c, liveReport{Type: "error", State: "unavailable", ID: id})
					return
				}
				s.wake(id, b)
			}
		}
	}
}

func (s *liveService) device(w http.ResponseWriter, r *http.Request) {
	c, err := liveUpgrade.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	c.SetReadLimit(512)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var hello struct {
		ID              string `json:"device_id"`
		Session, Secret string
	}
	if c.ReadJSON(&hello) != nil || !physicalID.MatchString(hello.ID) || !sessionID.MatchString(hello.Session) || len(hello.Secret) != 32 {
		return
	}
	id := hello.ID
	hash, err := s.hub.store.DeviceSecretHash(id)
	if err != nil || hash != sha256hex(hello.Secret) {
		return
	}
	s.hub.mu.RLock()
	d := s.hub.devs[id]
	s.hub.mu.RUnlock()
	if d == nil || d.transport != "mqtt" || d.session != hello.Session {
		return
	}
	s.mu.Lock()
	slot := s.slots[id]
	if slot == nil || slot.conn != nil {
		s.mu.Unlock()
		return
	}
	slot.conn = c
	s.mu.Unlock()
	b := slot.board
	defer func() {
		s.mu.Lock()
		slot.conn = nil
		s.mu.Unlock()
		b.report(id, "disconnected", 0)
	}()
	b.report(id, "connected", 0)
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for {
			c.SetReadDeadline(time.Now().Add(7 * time.Second))
			kind, p, e := c.ReadMessage()
			if e != nil || kind != websocket.TextMessage {
				return
			}
			if bytes.Equal(p, []byte("pong")) {
				continue
			}
			var ack liveReport
			if json.Unmarshal(p, &ack) != nil {
				return
			}
			if ack.Type == "live_stop" {
				select {
				case b.cancel <- id:
				default:
				}
				return
			}
			if ack.Type != "live_status" || ack.Seq == 0 {
				return
			}
			b.report(id, "displayed", ack.Seq)
		}
	}()
	var prev, next liveFrame
	tick := time.NewTicker(time.Second / 30)
	defer tick.Stop()
	ping := time.NewTicker(2 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-gone:
			return
		case <-b.done:
			liveWrite(c, websocket.TextMessage, []byte("stop"))
			return
		case <-ping.C:
			s.hub.mu.RLock()
			same := s.hub.devs[id] == d
			s.hub.mu.RUnlock()
			if !same || liveWrite(c, websocket.TextMessage, []byte("ping")) != nil {
				return
			}
		case <-tick.C:
			b.mu.Lock()
			if b.frame.seq == prev.seq {
				b.mu.Unlock()
				continue
			}
			next = b.frame
			b.mu.Unlock()
			if liveWrite(c, websocket.BinaryMessage, next.packet(&prev)) != nil {
				return
			}
			prev = next
		}
	}
}
