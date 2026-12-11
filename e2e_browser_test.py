#!/usr/bin/env python3
"""E2E stress test: video upload/transcode/group-push/play/pull/download ×N rounds.

Spawns persistent WS sim devices, binds them to a fresh test user, then loops:
  1. generate test clips with ffmpeg
  2. multi-file upload → verify library
  3. group push to all devices → verify stored
  4. play on all devices → verify ok
  5. pull file back from each device → byte-compare with library .bin
  6. download via /videos/ → byte-compare
Usage: python3 e2e_test.py [port] [rounds]
"""
import socket, base64, os, json, struct, sys, time, urllib.request, urllib.error, threading, subprocess, tempfile

HOST = "127.0.0.1"
PORT = int(sys.argv[1]) if len(sys.argv) > 1 else 6035
ROUNDS = int(sys.argv[2]) if len(sys.argv) > 2 else 10
FRAME = 25600

# ---------- minimal websocket client ----------
def ws_connect(port):
    s = socket.create_connection((HOST, port))
    key = base64.b64encode(os.urandom(16)).decode()
    s.sendall(f"GET /ws/device HTTP/1.1\r\nHost: {HOST}:{port}\r\n"
              "Upgrade: websocket\r\nConnection: Upgrade\r\n"
              f"Sec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n\r\n".encode())
    resp = b""
    while b"\r\n\r\n" not in resp: resp += s.recv(4096)
    assert b"101" in resp.split(b"\r\n")[0], resp
    return s

def _frame(s, opcode, data):
    mask = os.urandom(4)
    n = len(data)
    hdr = bytes([0x80 | opcode])
    if n < 126: hdr += bytes([0x80 | n])
    elif n < 65536: hdr += bytes([0x80 | 126]) + struct.pack(">H", n)
    else: hdr += bytes([0x80 | 127]) + struct.pack(">Q", n)
    s.sendall(hdr + mask + bytes(b ^ mask[i % 4] for i, b in enumerate(data)))

def ws_send(s, obj): _frame(s, 1, json.dumps(obj).encode())
def ws_send_bin(s, data): _frame(s, 2, data)

def _read_exact(s, n):
    b = b""
    while len(b) < n:
        c = s.recv(n - len(b))
        if not c: raise ConnectionError("closed")
        b += c
    return b

def ws_recv(s, timeout=30):
    s.settimeout(timeout)
    h = _read_exact(s, 2)
    op, ln = h[0] & 0x0F, h[1] & 0x7F
    if ln == 126: ln = struct.unpack(">H", _read_exact(s, 2))[0]
    elif ln == 127: ln = struct.unpack(">Q", _read_exact(s, 8))[0]
    data = _read_exact(s, ln) if ln else b""
    if op == 9:
        _frame(s, 0xA, data); return ws_recv(s, timeout)
    if op == 8: raise ConnectionError("close frame")
    return data if op == 2 else json.loads(data)

# ---------- API ----------
def api(path, body=None, tok=None, raw=False, binary_file=None):
    data, headers = None, {}
    if binary_file is not None:
        boundary = "----e2e" + base64.b16encode(os.urandom(6)).decode()
        fields, fname = binary_file
        parts = b""
        for k, v in fields.items():
            parts += f"--{boundary}\r\nContent-Disposition: form-data; name=\"{k}\"\r\n\r\n{v}\r\n".encode()
        fb = open(fname, "rb").read()
        parts += f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{os.path.basename(fname)}\"\r\nContent-Type: video/mp4\r\n\r\n".encode() + fb + f"\r\n--{boundary}--\r\n".encode()
        data, headers["Content-Type"] = parts, f"multipart/form-data; boundary={boundary}"
    elif body is not None:
        data, headers["Content-Type"] = json.dumps(body).encode(), "application/json"
    if tok: headers["Authorization"] = "Bearer " + tok
    req = urllib.request.Request(f"http://{HOST}:{PORT}{path}", data=data, headers=headers, method="POST" if (data is not None) else "GET")
    try:
        r = urllib.request.urlopen(req, timeout=120)
        return r.read() if raw else json.loads(r.read())
    except urllib.error.HTTPError as e:
        b = e.read()
        try: return {"ok": False, "error": f"HTTP {e.code}: " + json.loads(b).get("error", b.decode()[:200])}
        except Exception: return {"ok": False, "error": f"HTTP {e.code}: {b[:200]}"}

# ---------- persistent sim device ----------
class SimDev(threading.Thread):
    def __init__(self, dev_id):
        super().__init__(daemon=True)
        self.id = dev_id
        self.lib = {}          # name -> list[bytes]
        self.playing = None
        self.code = None
        self.err = None
        self.stop = False
    def run(self):
        try: self._run()
        except Exception as e: self.err = f"{type(e).__name__}: {e}"
    def _run(self):
        sfile = f"/tmp/e2e_secret_{self.id}.txt"
        secret = open(sfile).read().strip() if os.path.exists(sfile) else ""
        s = ws_connect(PORT)
        self.s = s
        ws_send(s, {"type": "login", "device_id": self.id, "secret": secret,
                    "fw": "1.4.0-e2e", "factory_reset": not secret})
        m = ws_recv(s)
        assert m["type"] == "login_ok", m
        if m.get("secret"): open(sfile, "w").write(m["secret"])
        self.send = lambda o: ws_send(s, o)
        self.send({"type": "bind_req"})
        last_hb = 0
        rxcnt, rxname, rxfps = 0, None, 12
        while not self.stop:
            if time.time() - last_hb > 15:
                self.send({"type": "heartbeat", "fw": "1.4.0-e2e", "ip": "10.9.9.9",
                           "rssi": -48, "top": 41.0, "bot": 38.5,
                           "playing": self.playing or "", "uptime": int(time.time()) % 100000})
                last_hb = time.time()
            try: m = ws_recv(s, timeout=5)
            except socket.timeout: continue
            if isinstance(m, bytes):  # binary frame = pushed video data
                if rxname:
                    self.lib.setdefault(rxname, []).append(m)
                    rxcnt += 1
                continue
            t = m.get("type")
            if t == "bind_code":
                self.code = m["code"]
            elif t == "cmd":
                out, ok = self.exec_cmd(m.get("cmd", ""), m.get("arg", ""))
                self.send({"type": "rsp", "id": m["id"], "ok": ok, "out": out})
            elif t == "video_start":
                rxname, rxfps = m["name"], m.get("fps", 12)
                if "." not in rxname: rxname += ".bin"   # FAT-style stored name
                self.lib[rxname] = []
            elif t == "video_end" and rxname:
                self.send({"type": "event", "event": "video_stored",
                           "data": {"name": rxname, "frames": len(self.lib[rxname])}})
                rxname = None
            elif t == "video_pull":
                self.serve_pull(m)
            elif t == "draw" or t == "frame":
                pass
            elif t == "ota":
                self.send({"type": "event", "event": "ota_start", "data": {"ver": m.get("ver")}})
    def exec_cmd(self, cmd, arg):
        if cmd == "videos":
            names = sorted(self.lib) + ["builtin1.bin", "builtin2.bin"]
            return "\n".join(f"  {i+1}. {n}" for i, n in enumerate(names)), True
        if cmd == "play":
            key = arg if arg in self.lib else arg + ".bin"
            if key in self.lib:
                self.playing = key
                return f"Playing: {key}", True
            return f"Failed to play: {arg}", False
        if cmd == "stop":
            self.playing = None; return "Stopped", True
        if cmd in ("info", "status", "temp"):
            return f"{cmd} ok", True
        if cmd == "next":
            return "next ok", True
        return f"unknown: {cmd}", False
    def serve_pull(self, m):
        name, pid = m["name"], m["id"]
        key = name if name in self.lib else name + ".bin"
        frames = self.lib.get(key)
        if frames is None:
            if name.startswith("builtin"):  # synthesize like a builtin anim
                frames = [bytes((i * 7 + j // 1000) % 256 for j in range(FRAME)) for i in range(48)]
            else:
                self.send({"type": "video_pull_end", "id": pid, "name": name,
                           "error": "not found: " + name})
                return
        self.send({"type": "video_pull_start", "id": pid, "name": name,
                   "frames": len(frames), "fps": 8})
        for fr in frames: ws_send_bin(self.s, fr)
        self.send({"type": "video_pull_end", "id": pid, "name": name})

# ---------- test driver ----------
def main():
    stamp = int(time.time())
    DEVS = json.loads(open("/tmp/e2e_devs.json").read())  # {"id": code}
    user = f"e2e_{stamp}"
    r = api("/api/eviyos/auth/register", {"username": user, "password": "e2epass123"})
    assert r.get("ok"), r
    tok = r["token"]
    for did, code in DEVS.items():
        r = api("/api/eviyos/bind", {"code": code}, tok)
        assert r.get("ok"), (did, r)
    devs = list(DEVS)
    print(f"== bound {len(devs)} browser-sim devices to {user} on :{PORT}")

    # sanity: devices API shows them
    dl = api("/api/eviyos/devices", tok=tok)
    found = {x["device_id"]: x for x in dl.get("devices", [])}
    for d in devs:
        assert d in found, f"{d} missing"
        assert found[d].get("online"), f"{d} offline"

    results = []
    os.makedirs("/tmp/e2e_clips", exist_ok=True)
    for it in range(1, ROUNDS + 1):
        ok, checks = True, []
        def retry(fn, tries=5, wait=6):
            last = None
            for _ in range(tries):
                last = fn()
                txt = str(last)
                if isinstance(last, (bytes,)) and len(last) > 200: return last
                if "device offline" not in txt and "pull timeout" not in txt and "502" not in txt: return last
                time.sleep(wait)
            return last
        def chk(name, cond, extra=""):
            nonlocal ok
            ok = ok and bool(cond)
            checks.append(("PASS" if cond else "FAIL", name, extra))
        try:
            # 1. generate 2 clips (multi-file upload)
            clips = []
            for k in range(2):
                fn = f"/tmp/e2e_clips/t{it}_{k}.mp4"
                subprocess.run(["ffmpeg", "-y", "-f", "lavfi", "-i",
                                f"testsrc=duration=1.2:size=320x80:rate=8", "-pix_fmt", "gray", fn],
                               check=True, capture_output=True)
                clips.append(fn)
            # 2. upload both
            names = []
            for fn in clips:
                d = api("/api/eviyos/videos/upload", tok=tok, binary_file=({"fps": "8"}, fn))
                chk(f"upload {os.path.basename(fn)}", d.get("ok"), str(d)[:120])
                if d.get("ok"): names.append(d["name"])
            vlist = api("/api/eviyos/videos", tok=tok).get("videos", [])
            lib = {v["name"]: v for v in vlist}
            for n in names: chk(f"{n} in library", n in lib)
            # 3. group push to all devices
            for n in names:
                for dev in devs:
                    d = retry(lambda: api(f"/api/eviyos/devices/{dev}/video", {"name": n}, tok))
                    chk(f"push {n}→{dev[-2:]}", isinstance(d,dict) and d.get("ok"), str(d)[:80])
            time.sleep(1.0)
            # 4. play on all devices
            for dev in devs:
                d = retry(lambda: api(f"/api/eviyos/devices/{dev}/cmd", {"cmd": "play", "arg": names[0]}, tok))
                chk(f"play {names[0]} on {dev[-2:]}", isinstance(d,dict) and d.get("ok") and "Playing" in str(d.get("out","")), str(d)[:100])
            # 5. pull back + byte-compare with library file
            for n in names:
                ref = open(f"/root/DO_MLP/server/videos/{n}.bin", "rb").read()
                for dev in devs:
                    pulled = retry(lambda: api(f"/api/eviyos/devices/{dev}/video-pull", {"name": n}, tok, raw=True))
                    chk(f"pull {n}←{dev[-2:]}", pulled == ref, f"{len(pulled) if isinstance(pulled,bytes) else pulled} vs {len(ref)}B")
            # 6. /videos/ download byte-compare
            for n in names:
                dl = api(f"/videos/{n}.bin", tok=tok, raw=True)
                ref = open(f"/root/DO_MLP/server/videos/{n}.bin", "rb").read()
                chk(f"download {n}", dl == ref, f"{len(dl)}B")
            # 7. negative: pull missing file
            bad = api(f"/api/eviyos/devices/{devs[0]}/video-pull", {"name": "nonexistent.bin"}, tok, raw=True)
            j = bad if isinstance(bad, dict) else json.loads(bad)
            chk("pull missing→error", bool(j.get("error")), str(j)[:80])
            # 8. cmd broadcast: videos listing on both
            for dev in devs:
                d = retry(lambda: api(f"/api/eviyos/devices/{dev}/media", tok=tok))
                fl = {f["name"] for f in d.get("files", [])} if isinstance(d,dict) else set()
                chk(f"media list {dev[-2:]}", all((n + ".bin") in fl or n in fl for n in names), str(list(fl))[:80])
        except Exception as e:
            ok = False
            checks.append(("FAIL", "exception", f"{type(e).__name__}: {e}"))
        fails = [c for c in checks if c[0] == "FAIL"]
        print(f"-- round {it}: {'PASS' if ok else 'FAIL'} ({len(checks)-len(fails)}/{len(checks)})")
        for st, nm, ex in fails: print(f"     {st} {nm}  {ex}")
        results.append((it, ok, checks))

    npass = sum(1 for _, o, _ in results if o)
    print(f"\n===== {npass}/{ROUNDS} rounds PASS =====")
    # leave browser sims running
    report = {"port": PORT, "rounds": ROUNDS, "passed": npass,
              "devices": devs, "user": user,
              "detail": [{"round": it, "ok": o,
                          "checks": [{"s": c[0], "n": c[1], "x": c[2]} for c in cs]}
                         for it, o, cs in results]}
    open("/tmp/e2e_report.json", "w").write(json.dumps(report, indent=1))
    sys.exit(0 if npass == ROUNDS else 1)

if __name__ == "__main__":
    main()
