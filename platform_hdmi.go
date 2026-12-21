package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"
)

// A device ID or name alone is not evidence that a device speaks HDMI commands.
func (a *API) hdmiScreen(id string) bool {
	d, ok := a.store.DeviceRowByID(id)
	return ok && (d.FW == "hdmi-v1" || slices.Contains(a.hub.Metadata(id).Capabilities, "hdmi_v1"))
}

func (a *API) hdmiDevices(w http.ResponseWriter, r *http.Request) {
	uid, _, ok := a.auth(r)
	if !ok {
		writeErr(w, 401, "auth required")
		return
	}
	devices, err := a.store.UserDevices(uid)
	if err != nil {
		writeErr(w, 500, "db error")
		return
	}
	list := []map[string]any{}
	for _, d := range devices {
		meta := a.hub.Metadata(d.DeviceID)
		if d.FW != "hdmi-v1" && !slices.Contains(meta.Capabilities, "hdmi_v1") {
			continue
		}
		list = append(list, map[string]any{
			"device_id": d.DeviceID, "fw": d.FW, "capabilities": meta.Capabilities,
			"online": a.hub.Online(d.DeviceID), "simulated": meta.Simulated,
			"rssi": meta.Telemetry["rssi"],
		})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "devices": list})
}

func (a *API) hdmiBind(w http.ResponseWriter, r *http.Request) {
	uid, user, ok := a.auth(r)
	if !ok {
		writeErr(w, 401, "auth required")
		return
	}
	var in struct {
		ID   string `json:"device_id"`
		Code string `json:"code"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil || (in.ID == "") == (in.Code == "") {
		writeErr(w, 400, "code or device_id required")
		return
	}
	id := in.ID
	if in.Code != "" {
		err := a.store.db.QueryRow("SELECT device_id FROM bind_codes WHERE code=? AND expires_at>=?",
			in.Code, time.Now().Unix()).Scan(&id)
		if err != nil {
			writeErr(w, 400, "invalid or expired code")
			return
		}
	}
	if !a.hdmiScreen(id) {
		writeErr(w, 422, "not an HDMI screen")
		return
	}
	// Do not consume a projector code or a code reissued for another device.
	// A failed binding must leave the original code usable.
	tx, err := a.store.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeErr(w, 500, "db error")
		return
	}
	defer tx.Rollback()
	if in.Code != "" {
		result, err := tx.Exec("DELETE FROM bind_codes WHERE code=? AND device_id=? AND expires_at>=?",
			in.Code, id, time.Now().Unix())
		if err != nil {
			writeErr(w, 500, "db error")
			return
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			writeErr(w, 400, "invalid or expired code")
			return
		}
	}
	_, err = tx.Exec("INSERT OR IGNORE INTO bindings(user_id,device_id,created_at) VALUES(?,?,?)",
		uid, id, time.Now().Unix())
	if err != nil || tx.Commit() != nil {
		writeErr(w, 500, "db error")
		return
	}
	a.hub.NotifyBound(id, user, true)
	event, _ := json.Marshal(map[string]string{"user": user})
	a.store.LogEvent(id, "bind", string(event))
	writeJSON(w, 200, map[string]any{"ok": true, "device_id": id})
}

func (a *API) hdmiCommand(w http.ResponseWriter, r *http.Request) {
	uid, _, ok := a.auth(r)
	if !ok {
		writeErr(w, 401, "auth required")
		return
	}
	id := r.PathValue("id")
	if strings.ContainsAny(id, "/\\") || !a.store.IsBound(uid, id) {
		writeErr(w, 403, "device not bound to this user")
		return
	}
	if !a.hdmiScreen(id) {
		writeErr(w, 422, "not an HDMI screen")
		return
	}
	var in struct {
		Cmd string `json:"cmd"`
		Arg string `json:"arg"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&in) != nil {
		writeErr(w, 400, "cmd required")
		return
	}
	switch in.Cmd {
	case "hdmi.state", "hdmi.result", "fs.list", "source.set", "player.play",
		"player.pause", "player.resume", "player.stop", "player.loop", "player.seek":
	default:
		writeErr(w, 422, "unsupported HDMI command")
		return
	}
	rsp, err := a.hub.SendCmd(id, in.Cmd, in.Arg)
	if err != nil {
		a.store.LogCmd(id, uid, in.Cmd, in.Arg, false, err.Error())
		writeErr(w, 502, err.Error())
		return
	}
	a.store.LogCmd(id, uid, in.Cmd, in.Arg, rsp.OK, rsp.Out)
	writeJSON(w, 200, map[string]any{"ok": rsp.OK, "out": rsp.Out, "task_id": rsp.ID})
}
