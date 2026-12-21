package main

import (
	"errors"
	"net/http"
)

// Resolve the requested software version before creating a task. Tasks always
// pin the actual release ID so a subsequent upload cannot change their image.
func (o *OTAService) resolveRelease(id, version, releaseID string) (string, error) {
	if version == "" {
		return releaseID, nil
	}
	if releaseID != "" || !versionPattern.MatchString(version) {
		return "", errors.New("请指定一个软件版本或固件 ID")
	}
	meta := o.store.metadata(id)
	files, err := o.releases()
	if err != nil {
		return "", err
	}
	var match string
	for _, f := range files {
		if f.Version != version || f.HardwareVersion != meta.HardwareVersion || f.HardwareProfile != meta.HardwareProfile {
			continue
		}
		if match != "" {
			return "", errors.New("同版本和硬件存在多个固件，请先核对固件库")
		}
		match = f.ID
	}
	if match == "" {
		return "", errors.New("该版本没有匹配设备硬件的固件")
	}
	return match, nil
}

// No device identity means catalog information only. Never advertise a
// downloadable image to legacy clients that do not identify their hardware.
func (o *OTAService) latestCatalog(w http.ResponseWriter) {
	files, err := o.releases()
	if err != nil {
		writeErr(w, 503, "firmware catalog unavailable")
		return
	}
	counts := map[string]map[string]int{}
	for _, f := range files {
		if counts[f.Version] == nil {
			counts[f.Version] = map[string]int{}
		}
		counts[f.Version][f.HardwareVersion]++
	}
	latest := "0.0.0"
	for v, hw := range counts {
		if hw["1.0.0"] != 1 || hw["2.0.0"] != 1 {
			continue
		}
		if cmp, err := compareVersion(v, latest); err == nil && cmp > 0 {
			latest = v
		}
	}
	if latest == "0.0.0" {
		o.noUpdate(w, "no complete release")
		return
	}
	writeJSON(w, 200, map[string]any{"code": 1, "message": "catalog only; device assignment required", "data": map[string]any{"version": latest, "hardware_versions": []string{"1.0.0", "2.0.0"}, "assigned": false}})
}
