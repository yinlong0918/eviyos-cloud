package main

import (
	"encoding/json"
	"net/http"
	"strings"
)

// Catalog deletion hides a release from future selections. Immutable bytes and
// release metadata remain available to tasks already created for that release.
func (a *API) handleOTAFirmwareItem(w http.ResponseWriter, r *http.Request) {
	uid, _, ok := a.auth(r)
	if !ok {
		writeErr(w, 401, "请先登录")
		return
	}
	if a.ota == nil {
		writeErr(w, 503, "OTA service unavailable")
		return
	}
	if r.Method != "PATCH" && r.Method != "DELETE" {
		writeErr(w, 405, "PATCH or DELETE required")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/eviyos/ota/firmwares/")
	a.ota.mu.Lock()
	defer a.ota.mu.Unlock()
	f, e := a.ota.release(id)
	if e != nil || f.Deleted {
		writeErr(w, 404, "固件不存在或已删除")
		return
	}
	var owner int64
	if e = a.store.db.QueryRow("SELECT created_by FROM firmware_releases WHERE id=?", id).Scan(&owner); e != nil {
		writeErr(w, 500, "读取固件失败")
		return
	}
	if owner != uid {
		writeErr(w, 403, "只能管理自己上传的固件")
		return
	}
	if r.Method == "DELETE" {
		_, e = a.store.db.Exec("INSERT INTO firmware_catalog(release_id,deleted) VALUES(?,1) ON CONFLICT(release_id) DO UPDATE SET deleted=1", id)
	} else {
		var edit struct {
			Filename string `json:"filename"`
			Notes    string `json:"notes"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8192)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if decoder.Decode(&edit) != nil || len(edit.Filename) > 255 || strings.TrimSpace(edit.Filename) == "" || strings.ContainsAny(edit.Filename, "/\\\r\n") || len(edit.Notes) > 2000 {
			writeErr(w, 400, "请填写文件名（255字节以内）和说明（2000字节以内）；版本和硬件需重新编译 BIN 后替换")
			return
		}
		tx, err := a.store.db.Begin()
		if err != nil {
			writeErr(w, 500, "保存失败")
			return
		}
		defer tx.Rollback()
		_, e = tx.Exec("UPDATE firmware_releases SET notes=? WHERE id=?", edit.Notes, id)
		if e == nil {
			_, e = tx.Exec("INSERT INTO firmware_catalog(release_id,filename) VALUES(?,?) ON CONFLICT(release_id) DO UPDATE SET filename=excluded.filename", id, edit.Filename)
		}
		if e == nil {
			e = tx.Commit()
		}
	}
	if e != nil {
		writeErr(w, 500, "保存失败")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
