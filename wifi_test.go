package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWifiCommandBoundsAndPasswordSemantics(t *testing.T) {
	password := strings.Repeat(`"`, 63)
	cmd, arg, err := wifiCommand("save", strings.Repeat(`"`, 32), &password)
	if err != nil || len(cmd)+1+len(arg) > 256 {
		t.Fatal("maximum printable credentials rejected", err)
	}
	var payload map[string]string
	if json.Unmarshal([]byte(arg), &payload) != nil || payload["password"] != password {
		t.Fatal("credentials changed")
	}
	_, arg, err = wifiCommand("save", "existing with spaces", nil)
	if err != nil || strings.Contains(arg, "password") {
		t.Fatal("omitted password must stay omitted")
	}
	empty := ""
	_, arg, err = wifiCommand("save", "open", &empty)
	if err != nil || !strings.Contains(arg, `"password":""`) {
		t.Fatal("explicit open password lost")
	}
	for _, ssid := range []string{"", strings.Repeat("x", 33), strings.Repeat("网", 11), "bad\nssid", "bad\x00ssid", string([]byte{255})} {
		if _, _, err = wifiCommand("save", ssid, &empty); err == nil {
			t.Fatal("invalid SSID accepted")
		}
	}
	tooLong := strings.Repeat("x", 64)
	if _, _, err = wifiCommand("save", "valid", &tooLong); err == nil {
		t.Fatal("oversize password accepted")
	}
}
func TestWifiProfilesAuthorizationExecutionAndRedaction(t *testing.T) {
	store := testStore(t)
	uid, _ := store.CreateUser("wifi-owner", "hash")
	store.CreateSession("wifi-token", uid, time.Hour)
	hub := NewHub(store)
	hub.mqttReady = true
	a := &API{store: store, hub: hub}
	id := "EVIYOS-001122334455"
	store.RegisterDevice(id, "hash", "1.3.5", "")
	store.Bind(uid, id)
	store.saveMetadata(id, DeviceMetadata{Transport: "mqtt", Capabilities: []string{"wifi_profiles_v1"}})
	fail := false
	calls := 0
	d := &DevConn{id: id, transport: "mqtt", lastHB: time.Now()}
	d.send = func(m *DevMsg) error {
		calls++
		out := "saved"
		if m.Cmd == "wifi_get" {
			out = `WIFICFG {"capacity":5,"count":1,"state":"connected","connected":true,"ssid":"Office","temporary":false,"aps":[{"ssid":"Office","secured":true,"password":"must-not-leak"}]}`
		}
		if fail {
			out = "Error: saved WiFi list full (5/5); delete an entry first"
		}
		hub.mu.RLock()
		pending := hub.pending[m.ID]
		hub.mu.RUnlock()
		pending.ch <- DevMsg{ID: m.ID, OK: !fail, Out: out}
		return nil
	}
	hub.devs[id] = d
	request := func(method, action, body, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/eviyos/devices/"+id+"/"+action, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		a.handleDeviceAction(w, r)
		return w
	}
	if w := request("GET", "wifi-profiles", "", ""); w.Code != 401 {
		t.Fatal("unauthenticated access", w.Code)
	}
	other, _ := store.CreateUser("other", "hash")
	store.CreateSession("other-token", other, time.Hour)
	if w := request("GET", "wifi-profiles", "", "other-token"); w.Code != 403 {
		t.Fatal("unbound access", w.Code)
	}
	if calls != 0 {
		t.Fatal("unauthorized request reached device")
	}
	if w := request("GET", "wifi-profiles", "", "wifi-token"); w.Code != 200 || strings.Contains(w.Body.String(), "must-not-leak") || strings.Contains(w.Body.String(), "password") {
		t.Fatal("status leaked credentials", w.Body.String())
	}
	if w := request("POST", "wifi-profiles", `{"op":"save","ssid":"Office","password":"test-secret"}`, "wifi-token"); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	fail = true
	if w := request("POST", "wifi-profiles", `{"op":"save","ssid":"six","password":"test-secret"}`, "wifi-token"); w.Code != 409 {
		t.Fatal("device rejection reported as success", w.Body.String())
	}
	fail = false
	// The generic console must receive the same audit redaction as the dedicated endpoint.
	w := request("POST", "cmd", `{"cmd":"wifi_save","arg":"{\"ssid\":\"Office\",\"password\":\"test-secret\"}"}`, "wifi-token")
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	rows, err := store.db.Query("SELECT arg,out FROM cmd_log")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var arg, out string
		rows.Scan(&arg, &out)
		n++
		if strings.Contains(arg+out, "test-secret") || arg != "[redacted]" {
			t.Fatal("credential retained in audit log")
		}
	}
	if n != 3 {
		t.Fatal("unexpected audit rows", n)
	}
	if w := request("PUT", "wifi-profiles", "", "wifi-token"); w.Code != 405 {
		t.Fatal("invalid method accepted")
	}
	store.saveMetadata(id, DeviceMetadata{Transport: "mqtt"})
	if w := request("GET", "wifi-profiles", "", "wifi-token"); w.Code != 422 {
		t.Fatal("old firmware was sent unsupported command")
	}
	store.saveMetadata(id, DeviceMetadata{Transport: "mqtt", Capabilities: []string{"wifi_profiles_v1"}})
	hub.mu.Lock()
	delete(hub.devs, id)
	hub.mu.Unlock()
	if w := request("POST", "wifi-profiles", `{"op":"delete","ssid":"Office"}`, "wifi-token"); w.Code != 502 {
		t.Fatal("offline request reported as success")
	}
}
