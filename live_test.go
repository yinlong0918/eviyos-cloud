package main

import (
	"github.com/gorilla/websocket"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLivePixels(t *testing.T) {
	var base, latest, copy liveFrame
	latest.seq = 1
	latest.pixels[0] = 10
	packet := latest.packet(&base)
	if !copy.apply(packet) || copy != latest || copy.apply(packet) {
		t.Fatal("snapshot or replay")
	}
	base = latest
	latest.seq = 2
	latest.pixels[liveSize-1] = 197
	p := latest.packet(&base)
	if len(p) != 17 || p[16] != 197 || !copy.apply(p) || copy != latest {
		t.Fatal("bottom-right region")
	}
	p[7] = 3
	p[9] = 255
	if copy.apply(p) || copy.apply(p[:15]) || copy != latest {
		t.Fatal("invalid bounds")
	}
}

func TestLiveRelay(t *testing.T) {
	s, _ := testOTA(t)
	uid, _ := s.CreateUser("artist", "hash")
	s.CreateSession("browser", uid, time.Hour)
	h := NewHub(s)
	ids := []string{"EVIYOS-001122334455", "EVIYOS-001122334466"}
	secret := strings.Repeat("a", 32)
	session := strings.Repeat("b", 24)
	wake := make(chan string, 8)
	for _, id := range ids {
		s.RegisterDevice(id, sha256hex(secret), "1.3.8", "")
		if err := s.saveMetadata(id, DeviceMetadata{Transport: "mqtt", Capabilities: []string{"live_ws_v1"}}); err != nil {
			t.Fatal(err)
		}
		s.Bind(uid, id)
		h.mu.Lock()
		h.mqttReady = true
		h.devs[id] = &DevConn{id: id, transport: "mqtt", session: session, lastHB: time.Now(), send: func(m *DevMsg) error { wake <- m.Cmd; return nil }}
		h.mu.Unlock()
	}
	mux := http.NewServeMux()
	registerLive(mux, h)
	server := httptest.NewServer(mux)
	defer server.Close()
	dial := func(kind string) *websocket.Conn {
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws/live/"+kind, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetReadDeadline(time.Now().Add(4 * time.Second))
		return c
	}
	begin := func(targets []string, state string) *websocket.Conn {
		c := dial("client")
		c.WriteJSON(map[string]any{"type": "live_start", "token": "browser", "device_ids": targets})
		var m liveReport
		if err := c.ReadJSON(&m); err != nil || m.State != state {
			t.Fatal(state, m, err)
		}
		return c
	}
	begin([]string{"EVIYOS-000000000000"}, "unavailable")
	browser := begin(ids, "ready")
	begin(ids, "busy")
	for range ids {
		select {
		case m := <-wake:
			if m != "live_open" {
				t.Fatal(m)
			}
		case <-time.After(time.Second):
			t.Fatal("no wake")
		}
	}
	connect := func(id, pass string) *websocket.Conn {
		dev := dial("device")
		dev.WriteJSON(map[string]string{"device_id": id, "session": session, "secret": pass})
		return dev
	}
	if _, _, err := connect(ids[0], strings.Repeat("x", 32)).ReadMessage(); err == nil {
		t.Fatal("bad secret")
	}
	devs := []*websocket.Conn{connect(ids[0], secret), connect(ids[1], secret)}
	var frame, base liveFrame
	frame.seq = 1
	frame.pixels[99] = 85
	browser.WriteMessage(websocket.BinaryMessage, frame.packet(&base))
	for _, dev := range devs {
		k, p, err := dev.ReadMessage()
		var got liveFrame
		if err != nil || k != websocket.BinaryMessage || !got.apply(p) || got != frame {
			t.Fatal("first frame", err)
		}
		dev.WriteJSON(liveReport{Type: "live_status", Seq: 1})
	}
	for n := 0; n < 2; {
		var m liveReport
		if err := browser.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		if m.State == "displayed" && m.Seq == 1 {
			n++
		}
	}
	base = frame
	frame.seq++
	frame.pixels[100] = 200
	browser.WriteMessage(websocket.BinaryMessage, frame.packet(&base))
	for _, dev := range devs {
		_, p, err := dev.ReadMessage()
		dst := base
		if err != nil || len(p) != 17 || !dst.apply(p) || dst != frame {
			t.Fatal("delta", err)
		}
	}
	devs[0].Close()
	for {
		var m liveReport
		if err := browser.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		if m.State == "disconnected" {
			break
		}
	}
	devs[0] = connect(ids[0], secret)
	if _, p, e := devs[0].ReadMessage(); e != nil || len(p) != liveHeader+liveSize || p[116] != 200 {
		t.Fatal("restore", e)
	}
	browser.WriteJSON(map[string]string{"type": "live_stop"})
	for _, dev := range devs {
		_, p, e := dev.ReadMessage()
		if e != nil || string(p) != "stop" {
			t.Fatal("restore playback", e)
		}
	}
	browser = begin(ids, "ready")
	dev := connect(ids[0], secret)
	dev.WriteJSON(map[string]string{"type": "live_stop"})
	for {
		var m liveReport
		if err := browser.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		if m.State == "device_stop" && m.ID == ids[0] {
			break
		}
	}
	for _, id := range ids {
		if !h.Online(id) {
			t.Fatal("MQTT lost")
		}
	}
}
