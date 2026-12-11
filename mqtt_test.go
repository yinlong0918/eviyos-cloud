package main

import (
	"encoding/json"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/gorilla/websocket"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	s, e := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.db.Close() })
	return s
}
func eventually(t *testing.T, f func() bool) {
	t.Helper()
	until := time.Now().Add(8 * time.Second)
	for time.Now().Before(until) {
		if f() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition timed out")
}
func mqttWait(t *testing.T, token mqtt.Token) {
	t.Helper()
	if !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		t.Fatal("MQTT operation failed", token.Error())
	}
}
func recv(t *testing.T, ch <-chan DevMsg) DevMsg {
	t.Helper()
	select {
	case m := <-ch:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("message timeout")
	}
	return DevMsg{}
}
func testBroker(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("MQTT_TEST_BROKER")
	if bin == "" {
		t.Skip("set MQTT_TEST_BROKER to a mosquitto binary for integration test")
	}
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	config := filepath.Join(t.TempDir(), "mosquitto.conf")
	os.WriteFile(config, []byte("listener "+strconv.Itoa(port)+" 127.0.0.1\nallow_anonymous true\n"), 0600)
	cmd := exec.Command(bin, "-c", config)
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	uri := "tcp://127.0.0.1:" + strconv.Itoa(port)
	eventually(t, func() bool {
		c, e := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 100*time.Millisecond)
		if e == nil {
			c.Close()
			return true
		}
		return false
	})
	return uri
}
func TestMQTTIntegration(t *testing.T) {
	uri := testBroker(t)
	s := testStore(t)
	h := NewHub(s)
	backend, e := startMQTT(h, uri, "test", "test", "test-backend")
	if e != nil {
		t.Fatal(e)
	}
	defer backend.Disconnect(100)
	eventually(t, func() bool { h.mu.RLock(); defer h.mu.RUnlock(); return h.mqttReady })
	id := "GL000-0000000000"
	session := "00112233445566778899aabb"
	auth, commands := make(chan DevMsg, 16), make(chan DevMsg, 16)
	times := make(chan DevMsg, 16)
	c := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(uri).SetClientID(id).SetCleanSession(true))
	mqttWait(t, c.Connect())
	defer c.Disconnect(100)
	mqttWait(t, c.Subscribe("eviyos/"+id+"/+", 1, func(_ mqtt.Client, m mqtt.Message) {
		var v DevMsg
		if json.Unmarshal(m.Payload(), &v) != nil {
			return
		}
		switch m.Topic() {
		case "eviyos/" + id + "/time_rsp":
			times <- v
		case "eviyos/" + id + "/auth":
			auth <- v
		case "eviyos/" + id + "/cmd":
			commands <- v
		}
	}))
	send := func(kind string, m DevMsg, retain bool) {
		m.DeviceID = id
		m.Session = session
		b, _ := json.Marshal(m)
		mqttWait(t, c.Publish("eviyos/"+id+"/"+kind, 1, retain, b))
	}
	login := DevMsg{Type: "login", FW: "1.3.1", HardwareVersion: "1.0.0", HardwareProfile: "legacy", Uptime: 100, Capabilities: []string{"text_commands", "https_ota_check"}}
	send("login", login, false)
	a := recv(t, auth)
	if a.Type != "login_ok" || len(a.Secret) != 32 {
		t.Fatal("new device must receive secret")
	}
	send("time_req", DevMsg{Type: "time_req", T1: 123456789}, false)
	clock := recv(t, times)
	if clock.Session != session || clock.T1 != 123456789 || clock.T2 < 1700000000000000 || clock.T3 < clock.T2 {
		t.Fatal("invalid time synchronization reply", clock)
	}
	secret := a.Secret
	send("login", login, false)
	if recv(t, auth).Secret != secret {
		t.Fatal("retry must reissue same initial secret")
	}
	login.Secret = "wrong"
	send("login", login, false)
	if recv(t, auth).Type != "login_err" {
		t.Fatal("wrong secret accepted")
	}
	login.Secret = secret
	send("login", login, false)
	if recv(t, auth).Type != "login_ok" {
		t.Fatal("persisted secret rejected")
	}
	temp := 40.0
	send("telemetry", DevMsg{Type: "telemetry", FW: "1.3.1", Uptime: 101, RSSI: -48, State: "playing", Playing: "demo.bin", BoardTemperature: &temp}, false)
	eventually(t, func() bool { return h.Metadata(id).Telemetry["state"] == "playing" })
	if h.Metadata(id).HardwareVersion != "1.0.0" || !h.Metadata(id).Simulated {
		t.Fatal("metadata missing")
	}
	result := make(chan DevMsg, 1)
	errs := make(chan error, 1)
	go func() { r, e := h.SendCmd(id, "pause", ""); result <- r; errs <- e }()
	cmd := recv(t, commands)
	if cmd.Session != session || cmd.ExpiresUptime < 101 {
		t.Fatal("command session/expiry missing")
	}
	stale, _ := json.Marshal(DevMsg{Type: "rsp", ID: cmd.ID, Session: "other", OK: true, Out: "forged"})
	mqttWait(t, c.Publish("eviyos/"+id+"/rsp", 1, false, stale)) // send overrides session below; use raw stale packet instead
	// Wrong device/session responses must not complete a pending task.
	// The real response is delivered next; its output must be the one returned.
	send("rsp", DevMsg{Type: "rsp", ID: cmd.ID, OK: true, Out: "paused"}, false)
	r := <-result
	if e := <-errs; e != nil || !r.OK || r.Out != "paused" {
		t.Fatal("command correlation failed", e, r.Out)
	}
	if e := h.RelayOTA(id, "1.4.0"); e == nil {
		t.Fatal("simulator OTA manifest allowed on real transport")
	}
	old := session
	session = "ffeeddccbbaa998877665544"
	send("login", login, false)
	if recv(t, auth).Type != "login_ok" {
		t.Fatal("reconnect rejected")
	}
	off := false
	b, _ := json.Marshal(DevMsg{Type: "status", Session: old, Online: &off})
	mqttWait(t, c.Publish("eviyos/"+id+"/status", 1, false, b))
	time.Sleep(50 * time.Millisecond)
	if !h.Online(id) {
		t.Fatal("stale LWT dropped current session")
	}
	h.mu.Lock()
	h.mqttReady = false
	h.mu.Unlock()
	if h.Metadata(id).ConnectionState != "unknown" {
		t.Fatal("subscriber outage must show unknown")
	}
	h.mu.Lock()
	h.mqttReady = true
	h.devs[id].lastHB = time.Now().Add(-31 * time.Second)
	h.mu.Unlock()
	eventually(t, func() bool { return !h.Online(id) })
	// Backend replacement recovers using the same device identity/secret.
	backend.Disconnect(100)
	h2 := NewHub(s)
	backend2, e := startMQTT(h2, uri, "test", "test", "test-backend-2")
	if e != nil {
		t.Fatal(e)
	}
	defer backend2.Disconnect(100)
	eventually(t, func() bool { h2.mu.RLock(); defer h2.mu.RUnlock(); return h2.mqttReady })
	send("login", login, false)
	if recv(t, auth).Type != "login_ok" {
		t.Fatal("backend restart login failed")
	}
	eventually(t, func() bool { return h2.Online(id) })
}
func TestWebSocketRegression(t *testing.T) {
	s := testStore(t)
	h := NewHub(s)
	server := httptest.NewServer(http.HandlerFunc(h.ServeDeviceWS))
	defer server.Close()
	c, _, e := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	c.WriteJSON(DevMsg{Type: "login", DeviceID: "EVIYOS-SIM-REGRESSION", FW: "1.2.0-sim"})
	var a DevMsg
	if e = c.ReadJSON(&a); e != nil || a.Type != "login_ok" {
		t.Fatal("WS login failed", e)
	}
	c.WriteJSON(DevMsg{Type: "heartbeat", Uptime: 10, Playing: "demo"})
	eventually(t, func() bool { _, _, hb, on := h.Live("EVIYOS-SIM-REGRESSION"); return on && hb != nil })
	ch := make(chan DevMsg, 1)
	go func() { r, _ := h.SendCmd("EVIYOS-SIM-REGRESSION", "status", ""); ch <- r }()
	var cmd DevMsg
	c.ReadJSON(&cmd)
	c.WriteJSON(DevMsg{Type: "rsp", ID: cmd.ID, OK: true, Out: "WS works"})
	if recv(t, ch).Out != "WS works" {
		t.Fatal("WS command failed")
	}
}

func TestMQTTProductionTestIsolation(t *testing.T) {
	uri := testBroker(t)
	prodStore, testStore2 := testStore(t), testStore(t)
	prod, test := NewHub(prodStore), NewHub(testStore2)
	bp, e := startMQTT(prod, uri, "test", "test", "bridge-134-6030")
	if e != nil {
		t.Fatal(e)
	}
	defer bp.Disconnect(100)
	bt, e := startMQTT(test, uri, "test", "test", "bridge-134-6035")
	if e != nil {
		t.Fatal(e)
	}
	defer bt.Disconnect(100)
	eventually(t, func() bool {
		prod.mu.RLock()
		p := prod.mqttReady
		prod.mu.RUnlock()
		test.mu.RLock()
		v := test.mqttReady
		test.mu.RUnlock()
		return p && v
	})
	id := "EVIYOS-001122334455"
	session := "00112233445566778899aabb"
	secret := "0123456789abcdef0123456789abcdef"
	for _, s := range []*Store{prodStore, testStore2} {
		s.RegisterDevice(id, sha256hex(secret), "1.3.4", "")
	}
	auth := make(chan string, 16)
	client := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(uri).SetClientID("134-device"))
	mqttWait(t, client.Connect())
	defer client.Disconnect(100)
	mqttWait(t, client.SubscribeMultiple(map[string]byte{"eviyos/" + id + "/auth": 1, "eviyos/test/" + id + "/auth": 1}, func(_ mqtt.Client, m mqtt.Message) { auth <- m.Topic() }))
	login := DevMsg{Type: "login", DeviceID: id, Secret: secret, Session: session, FW: "1.3.4", HardwareVersion: "2.0.0", HardwareProfile: "tof_motor", Uptime: 100}
	payload, _ := json.Marshal(login)
	mqttWait(t, client.Publish("eviyos/"+id+"/login", 1, false, payload))
	select {
	case topic := <-auth:
		if topic != "eviyos/"+id+"/auth" {
			t.Fatal("wrong prod responder")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no production auth")
	}
	if test.Online(id) {
		t.Fatal("test consumed production login")
	}
	mqttWait(t, client.Publish("eviyos/test/"+id+"/login", 1, false, payload))
	select {
	case topic := <-auth:
		if topic != "eviyos/test/"+id+"/auth" {
			t.Fatal("wrong test responder")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no test auth")
	}
	eventually(t, func() bool { return test.Online(id) })
	// A test-only offline message must leave the production session online.
	off := false
	payload, _ = json.Marshal(DevMsg{Type: "status", DeviceID: id, Session: session, Online: &off})
	mqttWait(t, client.Publish("eviyos/test/"+id+"/status", 1, false, payload))
	eventually(t, func() bool { return !test.Online(id) })
	if !prod.Online(id) {
		t.Fatal("test status affected production")
	}
	select {
	case topic := <-auth:
		t.Fatal("unexpected second auth responder", topic)
	case <-time.After(100 * time.Millisecond):
	}
}
