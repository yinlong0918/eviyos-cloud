package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProjectorMount(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Forwarded-Prefix") != "/projector" || r.Header.Get("X-Forwarded-Host") != "de.genlyn.com:6035" {
			t.Error("incorrect forwarding headers")
		}
		switch r.URL.Path {
		case "/":
			if r.Header.Get("Cookie") != "" {
				t.Error("other cookies forwarded")
			}
			w.Header().Add("Set-Cookie", "sid=example; Path=/; Domain=prod.genlyn.com; HttpOnly; SameSite=Lax")
			w.Header().Set("Location", "http://"+r.Host+"/login?next=%2F")
			w.WriteHeader(302)
		case "/login":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, `<link href="/static/theme.css"><script src='/js/main.js'></script><form action="/sign-in"><img src="//cdn.example/logo"><a href="/projector/help">Help</a>`)
		case "/js/main.js":
			w.Header().Set("Content-Type", "application/javascript")
			io.WriteString(w, `fetch('/api/login'); fetch("/profile"); const ws="/ws/data"; path.split("/");`)
		case "/static/theme.css":
			w.Header().Set("Content-Type", "text/css")
			io.WriteString(w, `body { background:url(/images/logo.svg) }`)
		case "/api/login":
			data, _ := io.ReadAll(r.Body)
			if r.Method != "POST" || string(data) != "example" || r.URL.RawQuery != "mode=1" ||
				r.Header.Get("Cookie") != "sid=example" || r.Header.Get("Origin") != "http://"+r.Host ||
				r.Header.Get("Referer") != "http://"+r.Host+"/login" {
				t.Error("login request changed")
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"filename":"/api/example"}`)
		case "/bad":
			w.Header().Set("Location", "//other.example/")
			w.WriteHeader(302)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	proxy := projectorProxy(upstream.URL)
	send := func(method, path, cookie string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://de.genlyn.com:6035/projector/"+path, strings.NewReader("example"))
		r.Header.Set("Origin", "http://de.genlyn.com:6035")
		r.Header.Set("Referer", "http://de.genlyn.com:6035/projector/login")
		r.Header.Set("Cookie", "eviyos=other"+cookie)
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, r)
		if w.Code != status || (status != 502 && w.Header().Get("X-Genlyn-Service") != "ProjectorPlatform") {
			t.Fatalf("%s status=%d body=%s", path, w.Code, w.Body.String())
		}
		return w
	}
	first := send("GET", "", "", 302)
	cookies := first.Result().Cookies()
	if first.Header().Get("Location") != "/projector/login?next=%2F" || len(cookies) != 1 ||
		cookies[0].Path != "/projector/" || cookies[0].Domain != "" || cookies[0].Name != "genlyn_pp_sid" || !cookies[0].HttpOnly {
		t.Fatalf("incorrect redirect or cookie: %v", first.Header())
	}
	login := send("GET", "login", "", 200).Body.String()
	for _, want := range []string{`href="/projector/static/theme.css"`, `src='/projector/js/main.js'`, `action="/projector/sign-in"`, `src="//cdn.example/logo"`, `href="/projector/help"`} {
		if !strings.Contains(login, want) {
			t.Errorf("missing %s in %s", want, login)
		}
	}
	js := send("GET", "js/main.js", "", 200).Body.String()
	if js != `fetch('/projector/api/login'); fetch("/projector/profile"); const ws="/projector/ws/data"; path.split("/");` {
		t.Error(js)
	}
	if css := send("GET", "static/theme.css", "", 200).Body.String(); !strings.Contains(css, "url(/projector/images/") {
		t.Error(css)
	}
	if data := send("POST", "api/login?mode=1", "; genlyn_pp_sid=example", 200).Body.String(); data != `{"filename":"/api/example"}` {
		t.Error(data)
	}
	send("GET", "bad", "", 502)
}

func TestProjectorAPISuffixes(t *testing.T) {
	r := httptest.NewRequest("GET", "http://upstream.example", nil)
	source := `const api="/api"; fetch(api+"/login"); fetch(api + "/media"); location.href="/login"; const ws="ws://"+location.host+"/ws/updates";`
	want := `const api="/projector/api"; fetch(api+"/login"); fetch(api + "/media"); location.href="/projector/login"; const ws="ws://"+location.host+"/projector/ws/updates";`
	if got := string(projectorText([]byte(source), r.URL)); got != want {
		t.Fatal(got)
	}
}
