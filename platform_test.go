package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGenlynPlatform(t *testing.T) {
	const original = "<html><body>legacy-console</body></html>"
	makeMux := func(addr string) *http.ServeMux {
		mux := http.NewServeMux()
		mountPlatform(mux, addr, []byte(original), func(page []byte) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { w.Write(page) }
		}, &API{})
		mux.HandleFunc("/api/eviyos/devices", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
		return mux
	}
	test, prod := makeMux(":6035"), makeMux(":6030")
	// ServeMux can use 301 or 307 for the trailing slash. The browser follows
	// Location, so do not depend on the optional redirect response body.
	redirect := httptest.NewRecorder()
	test.ServeHTTP(redirect, httptest.NewRequest(http.MethodGet, "/projector", nil))
	if redirect.Code != http.StatusMovedPermanently && redirect.Code != http.StatusTemporaryRedirect {
		t.Errorf("/projector: expected 301 or 307, got %d", redirect.Code)
	}
	if location := redirect.Header().Get("Location"); location != "/projector/" {
		t.Errorf("/projector: expected Location /projector/, got %q", location)
	}

	for _, tc := range []struct {
		mux    *http.ServeMux
		path   string
		status int
		body   string
	}{
		{test, "/", 200, "Genlyn_Platform"},
		{test, "/devices/", 200, "HDMI 小板控制"},
		{test, "/devices/cloud.js", 200, "/api/hdmi"},
		{test, "/eviyos/", 200, "legacy-console"},
		{test, "/api/hdmi/devices", 401, "auth required"},
		{test, "/api/eviyos/devices", 401, ""},
		{prod, "/", 200, original},
		{prod, "/devices/", 404, ""},
		{prod, "/eviyos/", 404, ""},
		{prod, "/projector/", 404, ""},
		{prod, "/api/hdmi/devices", 404, ""},
	} {
		w := httptest.NewRecorder()
		tc.mux.ServeHTTP(w, httptest.NewRequest("GET", tc.path, nil))
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.body) {
			t.Errorf("%s: status %d, expected %d and %q", tc.path, w.Code, tc.status, tc.body)
		}
	}
}

func TestPlatformHDMIIsolation(t *testing.T) {
	store, err := OpenStore(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()
	uid, err := store.CreateUser("owner", "hash")
	if err != nil {
		t.Fatal(err)
	}
	store.CreateSession("test-token", uid, time.Hour)
	api := &API{store: store, hub: NewHub(store)}
	mux := http.NewServeMux()
	mountPlatform(mux, ":6035", nil, func([]byte) http.HandlerFunc {
		return http.NotFound
	}, api)
	for id, fw := range map[string]string{"screen": "hdmi-v1", "other": "1.3.5", "screen2": "hdmi-v1"} {
		if err := store.RegisterDevice(id, "hash", fw, ""); err != nil {
			t.Fatal(err)
		}
	}
	request := func(method, path, body string, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, "/api/hdmi"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	store.SaveBindCode("123456", "other", 60)
	store.SaveBindCode("234567", "screen2", 60)
	request("POST", "/bind", `{"device_id":"other"}`, 422)
	request("POST", "/bind", `{"code":"123456"}`, 422)
	if _, ok := store.ConsumeBindCode("123456"); !ok || store.IsBound(uid, "other") {
		t.Fatal("HDMI binding changed projector state")
	}
	request("POST", "/devices/screen/cmd", `{"cmd":"hdmi.state"}`, 403)
	request("POST", "/bind", `{"device_id":"screen"}`, 200)
	request("POST", "/bind", `{"code":"234567"}`, 200)
	request("POST", "/bind", `{"code":"234567"}`, 400)
	if err := store.Bind(uid, "other"); err != nil {
		t.Fatal(err)
	}
	list := request("GET", "/devices", "", 200)
	if strings.Contains(list, "other") || !strings.Contains(list, `"screen"`) || !strings.Contains(list, `"screen2"`) {
		t.Fatal(list)
	}
	request("POST", "/devices/other/cmd", `{"cmd":"hdmi.state"}`, 422)
	request("POST", "/devices/screen/cmd", `{"cmd":"vstat"}`, 422)
}
