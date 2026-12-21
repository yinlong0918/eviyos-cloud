package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testImage(version, hardware, profile string) []byte {
	b := make([]byte, 24+8+512)
	b[0] = 0xE9
	b[1] = 1
	b[12] = 9
	b[23] = 1
	binary.LittleEndian.PutUint32(b[28:32], 512)
	binary.LittleEndian.PutUint32(b[32:36], 0xABCD5432)
	copy(b[48:80], version)
	copy(b[80:112], "eviyos_controller")
	copy(b[300:], `EVIYOS-MANIFEST:{"schema":1,"version":"`+version+`","hardware_version":"`+hardware+`","hardware_profile":"`+profile+`"}`)
	sum := byte(0xEF)
	for _, v := range b[32:] {
		sum ^= v
	}
	for (len(b)+1)%16 != 0 {
		b = append(b, 0)
	}
	b = append(b, sum)
	hash := sha256.Sum256(b)
	return append(b, hash[:]...)
}
func testOTA(t *testing.T) (*Store, *OTAService) {
	t.Helper()
	s := testStore(t)
	o, e := NewOTAService(s, filepath.Join(t.TempDir(), "firmwares"), "https://de.genlyn.com", "")
	if e != nil {
		t.Fatal(e)
	}
	return s, o
}
func TestFirmwareValidation(t *testing.T) {
	good := testImage("1.3.2", "1.0.0", "legacy")
	f, e := validateFirmware(good, "1.0.0", "")
	if e != nil || f.Version != "1.3.2" || f.HardwareSource != "embedded" {
		t.Fatal(e, f)
	}
	if _, e = validateFirmware(good, "2.0.0", ""); e == nil {
		t.Fatal("hardware mismatch accepted")
	}
	bad := append([]byte(nil), good...)
	bad[150] ^= 1
	if _, e = validateFirmware(bad, "1.0.0", ""); e == nil {
		t.Fatal("corrupt checksum accepted")
	}
	bad = append([]byte(nil), good...)
	bad[len(bad)-1] ^= 1
	if _, e = validateFirmware(bad, "1.0.0", ""); e == nil {
		t.Fatal("corrupt hash accepted")
	}
	if _, e = validateFirmware([]byte(`{"version":"1.4.0"}`), "1.0.0", ""); e == nil {
		t.Fatal("simulator manifest accepted")
	}
	for _, env := range []string{"TEST_FIRMWARE_HW1", "TEST_FIRMWARE_HW2"} {
		if name := os.Getenv(env); name != "" {
			b, e := os.ReadFile(name)
			if e != nil {
				t.Fatal(e)
			}
			hw := "1.0.0"
			if env == "TEST_FIRMWARE_HW2" {
				hw = "2.0.0"
			}
			f, e := validateFirmware(b, hw, "")
			if e != nil {
				t.Fatal("actual built binary rejected", e)
			}
			if expected := os.Getenv("TEST_FIRMWARE_VERSION"); expected != "" && f.Version != expected {
				t.Fatal("unexpected build version", f.Version)
			}
		}
	}
}
func TestOTADeviceIsolationAndRebootConfirmation(t *testing.T) {
	s, o := testOTA(t)
	id := "EVIYOS-001122334455"
	id2 := "EVIYOS-001122334456"
	for _, id := range []string{id, id2} {
		s.RegisterDevice(id, "hash", "1.3.1", "")
		s.saveMetadata(id, DeviceMetadata{Transport: "mqtt", HardwareVersion: "1.0.0", HardwareProfile: "legacy"})
	}
	data := testImage("1.3.2", "1.0.0", "legacy")
	f, e := validateFirmware(data, "1.0.0", "")
	if e != nil {
		t.Fatal(e)
	}
	f, e = o.saveRelease(data, f, 1)
	if e != nil {
		t.Fatal(e)
	}
	task, e := o.createTask(id, f.ID, "old-session")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = o.createTask(id, f.ID, "old"); e == nil {
		t.Fatal("duplicate task accepted")
	}
	query := func(id, hw string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		o.latest(w, httptest.NewRequest("GET", "/ota/latest?device_id="+id+"&current_version=1.3.1&hardware_version="+hw+"&hardware_profile=legacy", nil))
		return w
	}
	var out struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	json.Unmarshal(query(id2, "1.0.0").Body.Bytes(), &out)
	if out.Code != 1 {
		t.Fatal("unassigned device offered firmware")
	}
	json.Unmarshal(query(id, "2.0.0").Body.Bytes(), &out)
	if out.Code != 1 {
		t.Fatal("wrong hardware offered firmware")
	}
	json.Unmarshal(query(id, "1.0.0").Body.Bytes(), &out)
	if out.Code != 0 || out.Data["task_id"] != task.ID {
		t.Fatal("task not offered")
	}
	response := httptest.NewRecorder()
	o.download(response, httptest.NewRequest("GET", "/ota/firmware/"+f.ID+".bin", nil))
	if response.Code != 200 || !bytes.Equal(response.Body.Bytes(), data) {
		t.Fatal("binary download differs")
	}
	forged := httptest.NewRecorder()
	o.report(forged, httptest.NewRequest("POST", "/ota/upgrade/report", strings.NewReader(`{"device_id":"`+id+`","success":true,"version_after":"1.3.2"}`)))
	tasks, _ := o.tasks(id)
	if tasks[0].Status == "succeeded" {
		t.Fatal("HTTP report confirmed success without authenticated reboot")
	}
	o.OnLogin(id, "1.3.2", "1.0.0", "legacy", "old-session")
	tasks, _ = o.tasks(id)
	if tasks[0].Status == "succeeded" {
		t.Fatal("same boot session confirmed")
	}
	o.OnLogin(id, "1.3.2", "1.0.0", "legacy", "new-session")
	tasks, _ = o.tasks(id)
	if tasks[0].Status != "succeeded" {
		t.Fatal("reboot version not confirmed", tasks[0])
	}
	s.TouchDevice(id, "1.3.2", "")
	if _, e = o.createTask(id, f.ID, "new"); e == nil {
		t.Fatal("same-version task accepted")
	}
	s.TouchDevice(id, "1.4.0", "")
	if _, e = o.createTask(id, f.ID, "new"); e == nil {
		t.Fatal("downgrade task accepted")
	}
	s.saveMetadata(id2, DeviceMetadata{Transport: "mqtt", HardwareVersion: "2.0.0", HardwareProfile: "tof_motor"})
	if _, e = o.createTask(id2, f.ID, "new"); e == nil {
		t.Fatal("wrong-device hardware task accepted")
	}
}
func TestOTAUploadAndOwnership(t *testing.T) {
	s, o := testOTA(t)
	uid, e := s.CreateUser("owner", "testhash")
	if e != nil {
		t.Fatal(e)
	}
	other, _ := s.CreateUser("other", "testhash")
	s.CreateSession("owner-token", uid, time.Hour)
	s.CreateSession("other-token", other, time.Hour)
	h := NewHub(s)
	a := &API{store: s, hub: h, ota: o}
	image := testImage("1.3.2", "1.0.0", "legacy")
	var buf bytes.Buffer
	multi := multipart.NewWriter(&buf)
	part, _ := multi.CreateFormFile("file", "test.bin")
	part.Write(image)
	multi.WriteField("hardware_version", "1.0.0")
	multi.Close()
	r := httptest.NewRequest("POST", "/api/eviyos/ota/firmwares", &buf)
	r.Header.Set("Content-Type", multi.FormDataContentType())
	r.Header.Set("Authorization", "Bearer owner-token")
	w := httptest.NewRecorder()
	a.handleOTAFirmwares(w, r)
	if w.Code != 200 {
		t.Fatal("upload rejected", w.Body.String())
	}
	f, _ := o.releases()
	id := "EVIYOS-001122334455"
	s.RegisterDevice(id, "hash", "1.3.1", "")
	s.saveMetadata(id, DeviceMetadata{Transport: "mqtt", HardwareVersion: "1.0.0", HardwareProfile: "legacy"})
	s.Bind(uid, id)
	req := httptest.NewRequest("POST", "/api/eviyos/devices/"+id+"/ota-task", strings.NewReader(`{"release_id":"`+f[0].ID+`"}`))
	req.Header.Set("Authorization", "Bearer other-token")
	w = httptest.NewRecorder()
	a.handleDeviceAction(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatal("other user assigned task")
	}
}
func TestCommandFailureIsRecorded(t *testing.T) {
	s := testStore(t)
	uid, _ := s.CreateUser("owner", "hash")
	s.CreateSession("token", uid, time.Hour)
	id := "EVIYOS-001122334455"
	s.RegisterDevice(id, "hash", "1.3.1", "")
	s.Bind(uid, id)
	a := &API{store: s, hub: NewHub(s)}
	r := httptest.NewRequest("POST", "/api/eviyos/devices/"+id+"/cmd", strings.NewReader(`{"cmd":"vstat"}`))
	r.Header.Set("Authorization", "Bearer token")
	w := httptest.NewRecorder()
	a.handleDeviceAction(w, r)
	var n int
	s.db.QueryRow("SELECT count(*) FROM cmd_log WHERE device_id=? AND ok=0", id).Scan(&n)
	if w.Code != 502 || n != 1 {
		t.Fatal("failed command not recorded", w.Code, n)
	}
}

func TestFirmwareManifestVersionDiagnostic(t *testing.T) {
	b := testImage("1.3.5", "2.0.0", "tof_motor")
	b = bytes.Replace(b, []byte(`"version":"1.3.5"`), []byte(`"version":"1.3.4"`), 1)
	checksum := byte(0xef)
	for _, v := range b[32:544] {
		checksum ^= v
	}
	b[len(b)-33] = checksum
	sum := sha256.Sum256(b[:len(b)-32])
	copy(b[len(b)-32:], sum[:])
	if _, e := validateFirmware(b, "2.0.0", ""); e == nil || !strings.Contains(e.Error(), "应用版本 1.3.5，清单版本 1.3.4") {
		t.Fatal("misleading version diagnostic", e)
	}
	if _, e := validateFirmware(testImage("1.3.5", "1.0.0", "legacy"), "2.0.0", ""); e == nil || !strings.Contains(e.Error(), "BIN 为 HW1.0.0") {
		t.Fatal("missing actual hardware", e)
	}
}

func TestActualFirmwareUpload(t *testing.T) {
	for _, env := range []string{"TEST_FIRMWARE_HW1", "TEST_FIRMWARE_HW2"} {
		filename := os.Getenv(env)
		if filename == "" {
			continue
		}
		t.Run(env, func(t *testing.T) {
			data, e := os.ReadFile(filename)
			if e != nil {
				t.Fatal(e)
			}
			hw := "1.0.0"
			if env == "TEST_FIRMWARE_HW2" {
				hw = "2.0.0"
			}
			parsed, e := validateFirmware(data, hw, "")
			if e != nil {
				t.Fatal(e)
			}
			s, o := testOTA(t)
			uid, _ := s.CreateUser("real-bin-test", "hash")
			s.CreateSession("real-bin-token", uid, time.Hour)
			a := &API{store: s, ota: o}
			var buf bytes.Buffer
			multi := multipart.NewWriter(&buf)
			part, _ := multi.CreateFormFile("file", "eviyos_controller.bin")
			part.Write(data)
			multi.WriteField("hardware_version", hw)
			multi.WriteField("version", parsed.Version)
			multi.WriteField("expected_md5", parsed.MD5)
			multi.Close()
			r := httptest.NewRequest("POST", "/api/eviyos/ota/firmwares", &buf)
			r.Header.Set("Authorization", "Bearer real-bin-token")
			r.Header.Set("Content-Type", multi.FormDataContentType())
			w := httptest.NewRecorder()
			a.handleOTAFirmwares(w, r)
			if w.Code != 200 {
				t.Fatal("real binary upload rejected", w.Code, w.Body.String())
			}
			releases, e := o.releases()
			if e != nil || len(releases) != 1 || releases[0].MD5 != parsed.MD5 || releases[0].SHA256 != parsed.SHA256 || releases[0].Version != parsed.Version || releases[0].HardwareVersion != hw {
				t.Fatal("saved binary metadata mismatch", e)
			}
		})
	}
}
