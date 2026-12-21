package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOTAVersionSelection(t *testing.T) {
	s, o := testOTA(t)
	for _, d := range []struct{ id, hw, profile string }{
		{"EVIYOS-001122334455", "1.0.0", "legacy"},
		{"EVIYOS-001122334456", "2.0.0", "tof_motor"},
	} {
		s.RegisterDevice(d.id, "hash", "1.3.5", "")
		s.saveMetadata(d.id, DeviceMetadata{Transport: "mqtt", HardwareVersion: d.hw, HardwareProfile: d.profile})
		if _, err := o.resolveRelease(d.id, "1.3.7", ""); err == nil {
			t.Fatal("missing variant accepted")
		}
		data := testImage("1.3.7", d.hw, d.profile)
		f, err := validateFirmware(data, d.hw, "")
		if err != nil {
			t.Fatal(err)
		}
		f, err = o.saveRelease(data, f, 1)
		if err != nil {
			t.Fatal(err)
		}
		got, err := o.resolveRelease(d.id, "1.3.7", "")
		if err != nil || got != f.ID {
			t.Fatal(d, got, err)
		}
		if _, err = o.resolveRelease(d.id, "1.3.7", f.ID); err == nil {
			t.Fatal("ambiguous selection")
		}
		w := httptest.NewRecorder()
		o.latest(w, httptest.NewRequest("GET", "/ota/latest?device_id="+d.id, nil))
		if strings.Contains(w.Body.String(), "download_url") {
			t.Fatal("unassigned download")
		}
	}
	w := httptest.NewRecorder()
	o.latest(w, httptest.NewRequest("GET", "/ota/latest", nil))
	if !strings.Contains(w.Body.String(), "1.3.7") || strings.Contains(w.Body.String(), "download_url") {
		t.Fatal(w.Body.String())
	}
}
