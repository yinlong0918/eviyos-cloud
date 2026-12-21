package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFirmwareCatalogLifecycle(t *testing.T) {
	s, o := testOTA(t)
	uid, _ := s.CreateUser("catalog-owner", "hash")
	other, _ := s.CreateUser("catalog-other", "hash")
	s.CreateSession("catalog-token", uid, time.Hour)
	s.CreateSession("other-token", other, time.Hour)
	a := &API{store: s, ota: o, hub: NewHub(s)}
	upload := func(version, expected, replace, token string, expectedMD5 ...string) (int, FirmwareRelease) {
		t.Helper()
		var buf bytes.Buffer
		m := multipart.NewWriter(&buf)
		p, _ := m.CreateFormFile("file", "controller.bin")
		p.Write(testImage(version, "1.0.0", "legacy"))
		m.WriteField("hardware_version", "1.0.0")
		m.WriteField("version", expected)
		m.WriteField("replace_id", replace)
		if len(expectedMD5) > 0 {
			m.WriteField("expected_md5", expectedMD5[0])
		}
		m.Close()
		r := httptest.NewRequest("POST", "/api/eviyos/ota/firmwares", &buf)
		r.Header.Set("Content-Type", m.FormDataContentType())
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		a.handleOTAFirmwares(w, r)
		var d struct {
			Firmware FirmwareRelease `json:"firmware"`
		}
		json.Unmarshal(w.Body.Bytes(), &d)
		return w.Code, d.Firmware
	}
	item := func(method, id, body, token string) int {
		r := httptest.NewRequest(method, "/api/eviyos/ota/firmwares/"+id, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		a.handleOTAFirmwareItem(w, r)
		return w.Code
	}
	if code, _ := upload("1.3.5", "1.3.6", "", "catalog-token"); code != 400 {
		t.Fatal("mismatched version accepted", code)
	}
	if code, _ := upload("1.3.5", "1.3.5", "", "catalog-token", "00000000000000000000000000000000"); code != 400 {
		t.Fatal("wrong local MD5 accepted", code)
	}
	code, f := upload("1.3.5", "1.3.5", "", "catalog-token")
	if code != 200 || f.Filename != "controller.bin" {
		t.Fatal("upload failed", code, f)
	}
	if item("PATCH", f.ID, `{"filename":"renamed.bin","notes":"release notes"}`, "other-token") != 403 {
		t.Fatal("non-owner edited release")
	}
	if item("DELETE", f.ID, "", "other-token") != 403 {
		t.Fatal("non-owner deleted release")
	}
	if item("PATCH", f.ID, `{"filename":"x.bin","version":"9.9.9"}`, "catalog-token") != 400 {
		t.Fatal("embedded version editable")
	}
	if item("PATCH", f.ID, `{"filename":"renamed.bin","notes":"release notes"}`, "catalog-token") != 200 {
		t.Fatal("metadata update failed")
	}
	edited, _ := o.release(f.ID)
	if edited.Filename != "renamed.bin" || edited.Notes != "release notes" || edited.Version != "1.3.5" {
		t.Fatal(edited)
	}
	id := "EVIYOS-001122334455"
	s.RegisterDevice(id, "hash", "1.3.4", "")
	s.saveMetadata(id, DeviceMetadata{Transport: "mqtt", HardwareVersion: "1.0.0", HardwareProfile: "legacy"})
	task, e := o.createTask(id, f.ID, "session")
	if e != nil {
		t.Fatal(e)
	}
	if code, _ := upload("1.3.6", "1.3.6", f.ID, "other-token"); code != 403 {
		t.Fatal("non-owner replaced", code)
	}
	code, replacement := upload("1.3.6", "1.3.6", f.ID, "catalog-token")
	if code != 200 || replacement.ID == f.ID {
		t.Fatal("replacement failed", code)
	}
	old, _ := o.release(f.ID)
	if !old.Deleted {
		t.Fatal("replacement did not retire old catalog item")
	}
	data, e := os.ReadFile(filepath.Join(o.directory, f.ID+".bin"))
	if e != nil || !bytes.Equal(data, testImage("1.3.5", "1.0.0", "legacy")) {
		t.Fatal("original task binary changed", e)
	}
	tasks, _ := o.tasks(id)
	if len(tasks) != 1 || tasks[0].ID != task.ID || tasks[0].ReleaseID != f.ID || tasks[0].TargetVersion != "1.3.5" {
		t.Fatal("task rewritten", tasks)
	}
	if _, e = o.validateTask(id, f.ID); e == nil {
		t.Fatal("retired firmware accepted for new task")
	}
	list, _ := o.releases()
	if len(list) != 1 || list[0].ID != replacement.ID {
		t.Fatal("retired firmware listed", list)
	}
	if item("DELETE", replacement.ID, "", "catalog-token") != 200 {
		t.Fatal("delete failed")
	}
	list, _ = o.releases()
	if len(list) != 0 {
		t.Fatal("deleted release listed")
	}
	if item("PATCH", replacement.ID, `{"filename":"x.bin","notes":""}`, "catalog-token") != 404 {
		t.Fatal("deleted item editable")
	}
	code, restored := upload("1.3.6", "1.3.6", "", "catalog-token")
	if code != 200 || restored.ID != replacement.ID || restored.Deleted {
		t.Fatal("reupload did not restore own deleted release", code)
	}
	// Startup is additive and idempotent, including legacy releases with no catalog row.
	if _, e = NewOTAService(s, o.directory, "https://example.test", ""); e != nil {
		t.Fatal(e)
	}
}
