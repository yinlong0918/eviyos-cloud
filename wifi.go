package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"
)

// Credentials stay on the device. Status is explicitly decoded to a password-free type.
type SavedWifi struct {
	SSID    string `json:"ssid"`
	Secured bool   `json:"secured"`
}
type WifiProfiles struct {
	Capacity  int         `json:"capacity"`
	Count     int         `json:"count"`
	State     string      `json:"state"`
	Connected bool        `json:"connected"`
	SSID      string      `json:"ssid"`
	Temporary bool        `json:"temporary"`
	RSSI      *int        `json:"rssi,omitempty"`
	APs       []SavedWifi `json:"aps"`
}

func validWifiText(s string, max int, empty bool) bool {
	if !utf8.ValidString(s) || len(s) > max || (!empty && s == "") {
		return false
	}
	for _, c := range []byte(s) {
		if c < 32 || c == 127 {
			return false
		}
	}
	return true
}
func wifiCommand(op, ssid string, password *string) (string, string, error) {
	if !validWifiText(ssid, 32, false) || (password != nil && !validWifiText(*password, 63, true)) {
		return "", "", errWifiInput
	}
	cmd := "wifi_save"
	payload := map[string]any{"ssid": ssid}
	if op == "delete" {
		cmd = "wifi_delete"
	} else if op != "save" {
		return "", "", errWifiInput
	}
	if cmd == "wifi_save" && password != nil {
		payload["password"] = *password
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return "", "", err
	}
	arg := strings.TrimSuffix(buf.String(), "\n")
	if len(cmd)+1+len(arg) > 256 {
		return "", "", errWifiInput
	}
	return cmd, arg, nil
}

type wifiInputError struct{}

func (wifiInputError) Error() string {
	return "invalid operation, SSID or password (32/63 UTF-8 bytes maximum; no control characters)"
}

var errWifiInput error = wifiInputError{}

// Called only after the normal bound-device authorization check.
func (a *API) handleWifiProfiles(w http.ResponseWriter, r *http.Request, deviceID string, uid int64) {
	if !hasCapability(a.hub.Metadata(deviceID), "wifi_profiles_v1") {
		writeErr(w, 422, "device firmware does not support five saved Wi-Fi profiles")
		return
	}
	if r.Method == http.MethodGet {
		rsp, err := a.hub.SendCmd(deviceID, "wifi_get", "")
		if err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		if !rsp.OK {
			writeErr(w, 409, "device could not read Wi-Fi profiles")
			return
		}
		raw := strings.TrimSpace(rsp.Out)
		if !strings.HasPrefix(raw, "WIFICFG ") {
			writeErr(w, 502, "invalid device Wi-Fi status")
			return
		}
		var status WifiProfiles
		if json.Unmarshal([]byte(strings.TrimPrefix(raw, "WIFICFG ")), &status) != nil || status.Capacity != 5 || status.Count != len(status.APs) || status.Count > 5 {
			writeErr(w, 502, "invalid device Wi-Fi status")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "profiles": status})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		writeErr(w, 405, "method not allowed")
		return
	}
	var in struct {
		Op       string  `json:"op"`
		SSID     string  `json:"ssid"`
		Password *string `json:"password"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil {
		writeErr(w, 400, "invalid Wi-Fi profile request")
		return
	}
	cmd, arg, err := wifiCommand(in.Op, in.SSID, in.Password)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	rsp, err := a.hub.SendCmd(deviceID, cmd, arg)
	if err != nil {
		a.store.LogCmd(deviceID, uid, cmd, "", false, "")
		writeErr(w, 502, err.Error())
		return
	}
	a.store.LogCmd(deviceID, uid, cmd, "", rsp.OK, "")
	if !rsp.OK {
		writeErr(w, 409, rsp.Out)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "out": rsp.Out})
}
