#!/usr/bin/env python3
"""Persistent virtual projector farm — replaces browser /sim devices.

Runs N full-protocol devices on a local WS connection (never flaps).
Each device: heartbeat, cmd exec (videos/play/rename/del/wifi_*), video
push store, video_pull serve, wifi provisioning sequence, auto-reconnect.

State persists under STATEDIR/<id>/ (pushed .bin files + meta.json).

Usage: python3 sim_farm.py [port] [count] [prefix]
  defaults: port=6035 count=4 prefix=EVIYOS-VSIM
"""
import socket, base64, os, json, struct, sys, time, urllib.request, urllib.error, threading, random

HOST = "127.0.0.1"
PORT = int(sys.argv[1]) if len(sys.argv) > 1 else 6035
COUNT = int(sys.argv[2]) if len(sys.argv) > 2 else 4
PREFIX = sys.argv[3] if len(sys.argv) > 3 else "EVIYOS-VSIM"
FRAME = 25600
STATEDIR = os.environ.get("SIMFARM_DIR", "/root/DO_MLP/simfarm")
FW = "1.5.0-farm"

BUILTINS = ["scroll.bin", "bounce.bin", "rain.bin", "wave.bin",
            "plasma.bin", "fire.bin", "snake.bin", "clock.bin"]

# ---------- minimal websocket client (device role: masked frames) ----------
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

def ws_recv(s, timeout=5, wmu=None):
    s.settimeout(timeout)
    consumed = [0]  # bytes read for the current frame — mid-frame timeout is fatal
    def rd(n):
        b = b""
        while len(b) < n:
            try:
                c = s.recv(n - len(b))
            except socket.timeout:
                if consumed[0] == 0: raise          # idle timeout — caller retries
                raise ConnectionError("mid-frame timeout — stream desynced")
            if not c: raise ConnectionError("closed")
            b += c
            consumed[0] += len(c)
        return b
    op = None
    while True:
        consumed[0] = 0  # reset per frame — idle timeouts are fine between frames
        h = rd(2)
        op = h[0] & 0x0F
        ln = h[1] & 0x7F
        if ln == 126: ln = struct.unpack(">H", rd(2))[0]
        elif ln == 127: ln = struct.unpack(">Q", rd(8))[0]
        if ln > 8 * 1024 * 1024: raise ConnectionError(f"bogus frame len {ln}")
        data = rd(ln) if ln else b""
        if op == 9:  # ping -> pong (under send lock like every other frame)
            if wmu: wmu.acquire()
            try: _frame(s, 0xA, data)
            finally:
                if wmu: wmu.release()
            continue
        if op in (1, 2): break
    return json.loads(data) if op == 1 else data

def log(*a):
    print(time.strftime("%H:%M:%S"), *a, flush=True)

# ---------- device ----------
class FarmDev(threading.Thread):
    def __init__(self, dev_id):
        super().__init__(daemon=True)
        self.id = dev_id
        self.dir = os.path.join(STATEDIR, dev_id)
        os.makedirs(self.dir, exist_ok=True)
        self.meta_file = os.path.join(self.dir, "meta.json")
        self.meta = {"secret": "", "wifiAps": [], "wifiSSID": "",
                     "delSet": [], "renMap": {}, "fw": FW}
        try: self.meta.update(json.load(open(self.meta_file)))
        except Exception: pass
        self.playing = None
        self.t0 = time.time()
        self.wmu = threading.Lock()  # one writer on the socket at a time
        self.meta_lock = threading.RLock()
        self.ota_lock = threading.Lock()
        self.last_ota_id = None

    # ---- persisted state ----
    def save_meta(self):
        with self.meta_lock:
            temporary = self.meta_file + ".tmp"
            with open(temporary, "w") as f:
                json.dump(self.meta, f)
                f.flush()
                os.fsync(f.fileno())
            os.replace(temporary, self.meta_file)

    def lib(self):
        return sorted(f for f in os.listdir(self.dir) if f.endswith(".bin"))

    def store(self, name, frames):
        with open(os.path.join(self.dir, name), "wb") as f:
            for fr in frames: f.write(fr)

    def load(self, name):
        d = open(os.path.join(self.dir, name), "rb").read()
        return [d[i:i + FRAME] for i in range(0, len(d), FRAME)]

    def resolve(self, name):
        """map a display/file name to (kind, key): 'lib' file or 'builtin'"""
        if name in self.lib(): return ("lib", name)
        if name + ".bin" in self.lib(): return ("lib", name + ".bin")
        b = self.meta["renMap"].get(name, name)
        for cand in (b, b + ".bin", name, name + ".bin"):
            if cand in BUILTINS and cand not in self.meta["delSet"]:
                return ("builtin", cand)
        return (None, None)

    # ---- simulated hardware behaviours ----
    def set_wifi(self, aps):
        self.meta["wifiAps"] = aps[:10]
        self.meta["wifiSSID"] = ""
        self.save_meta()
        def seq():
            for i, ap in enumerate(self.meta["wifiAps"]):
                time.sleep(1.2)
                self.send({"type": "event", "event": "wifi_try",
                           "data": {"ssid": ap["ssid"], "idx": i + 1}})
                bad = any(k in ap["ssid"].lower() for k in ("fail", "bad", "offline")) or not ap["ssid"]
                if bad:
                    self.send({"type": "event", "event": "wifi_try_fail",
                               "data": {"ssid": ap["ssid"], "idx": i + 1}})
                    continue
                self.meta["wifiSSID"] = ap["ssid"]; self.save_meta()
                self.send({"type": "event", "event": "wifi_connected",
                           "data": {"ssid": ap["ssid"], "ip": "10.9.9." + str(random.randint(2, 250))}})
                return
            self.send({"type": "event", "event": "wifi_failed", "data": {}})
        threading.Thread(target=seq, daemon=True).start()

    def serve_pull(self, m):
        name, pid = m["name"], m["id"]
        kind, key = self.resolve(name)
        if kind == "lib": frames = self.load(key)
        elif kind == "builtin":
            frames = [bytes((i * 7 + j // 977) % 256 for j in range(FRAME)) for i in range(48)]
        else:
            self.send({"type": "video_pull_end", "id": pid, "name": name,
                       "error": "not found: " + name})
            return
        self.send({"type": "video_pull_start", "id": pid, "name": name,
                   "frames": len(frames), "fps": 8})
        for fr in frames:
            with self.wmu: ws_send_bin(self.s, fr)
        self.send({"type": "video_pull_end", "id": pid, "name": name})

    def exec_cmd(self, cmd, arg):
        c = cmd.strip().lower()
        if c == "videos" or c == "media":
            names = [b for b in BUILTINS if b not in self.meta["delSet"]]
            names = [self.meta["renMap"].get(n, n) for n in names]
            names += [n + " [sd]" for n in self.lib()]
            out = [f"  {i+1}. {n}" for i, n in enumerate(names)]
            out.append(f"Total: {len(names)} files")
            out.append("Mode: seq")
            return "\r\n".join(out), True
        if c == "play":
            kind, key = self.resolve(arg)
            if kind:
                self.playing = key
                return f"Playing: {key}", True
            return f"Failed to play: {arg}", False
        if c == "stop":
            self.playing = None; return "Stopped", True
        if c == "next":
            names = self.lib() or BUILTINS
            self.playing = names[(names.index(self.playing) + 1) % len(names)] if self.playing in names else names[0]
            return f"Next: {self.playing}", True
        if c in ("info", "status", "temp", "frames", "volt", "fan", "device_id",
                 "bright", "mode", "duration", "speed", "prev"):
            return f"{c} ok" if c != "info" else \
                f"Device: {self.id}\r\nFW: {self.meta['fw']}\r\nUptime: {int(time.time()-self.t0)}s\r\nSD: {len(self.lib())} files", True
        if c == "wifi_status":
            s = self.meta["wifiSSID"]
            return f"WiFi: {('Connected: ' + s) if s else 'not configured'}, RSSI: -47dBm", True
        if c == "wifi_list":
            aps = self.meta["wifiAps"]
            if not aps: return "WiFi list: empty", True
            return "\r\n".join(f"  {i+1}. {a['ssid']}{' [connected]' if self.meta['wifiSSID'] == a['ssid'] else ''}"
                               for i, a in enumerate(aps)), True
        if c == "wifi_get":
            return "WIFICFG " + json.dumps({"aps": self.meta["wifiAps"]}), True
        if c == "ble_status":
            return "BLE: Simulated", True
        if c == "ota_status":
            return f"OTASTATUS idle\r\nOTA VERSION: {self.meta['fw']}", True
        if c == "ota_check":
            return f"OTASTATUS checking\r\nOTASTATUS current v={self.meta['fw']} — cloud can push OTA", True
        if c == "bind_code":
            self.send({"type": "bind_req"})
            return "Requesting bind code...", True
        if c == "rename":
            parts = arg.split()
            if len(parts) != 2: return "Error: usage: rename <old> <new>", False
            old, new = parts
            nn = new if "." in new else new + ".bin"
            kind, key = self.resolve(old)
            if kind == "lib":
                os.rename(os.path.join(self.dir, key), os.path.join(self.dir, nn))
                if self.playing == key: self.playing = nn
                return f"Renamed {key} → {nn}", True
            if kind == "builtin":
                self.meta["renMap"][nn] = key  # new name → original builtin
                self.save_meta()
                return f"Renamed {key} → {nn}", True
            return f"Error: not found: {old}", False
        if c in ("del", "rm"):
            kind, key = self.resolve(arg)
            if kind == "lib":
                os.remove(os.path.join(self.dir, key))
                if self.playing == key: self.playing = None
                return f"Deleted {key}", True
            if kind == "builtin":
                self.meta["delSet"].append(key); self.save_meta()
                if self.playing == key: self.playing = None
                return f"Deleted {key}", True
            return f"Error: not found: {arg}", False
        return f"Error: Unknown command: {cmd}", False

    def start_ota(self, message):
        task_id, version = message.get("id", ""), message.get("ver", "")
        if not task_id or self.last_ota_id == task_id or not self.ota_lock.acquire(False):
            return
        self.last_ota_id = task_id
        connection = self.s
        def emit(event, **extra):
            with self.wmu:
                ws_send(connection, {"type": "event", "event": event,
                        "data": {"task_id": task_id, "ver": version, **extra}})
        def upgrade():
            try:
                url = "/fw/simulator/" + version + ".json"
                if message.get("url") != url or version not in ("1.5.1-farm", "1.5.2-farm", "1.5.3-farm"):
                    raise ValueError("invalid simulator upgrade package")
                def version_key(v):
                    if not v.endswith("-farm"): raise ValueError("invalid simulator version")
                    return tuple(int(part) for part in v[:-5].split("."))
                if version_key(version) <= version_key(self.meta["fw"]):
                    raise ValueError("same version or downgrade rejected")
                emit("ota_start")
                with urllib.request.urlopen(f"http://{HOST}:{PORT}" + url, timeout=10) as response:
                    manifest = json.load(response)
                if manifest.get("kind") != "simulator" or manifest.get("version") != version:
                    raise ValueError("simulator manifest mismatch")
                for pct in range(10, 101, 10):
                    time.sleep(float(os.environ.get("SIMFARM_OTA_TICK", "1")))
                    emit("ota_progress", pct=pct)
                with self.meta_lock:
                    before = self.meta["fw"]
                    self.meta["fw"] = version
                    try: self.save_meta()
                    except Exception:
                        self.meta["fw"] = before
                        raise
                emit("ota_done")
                log(f"[{self.id}] simulated OTA saved {version}; reconnecting")
                # Force a new authenticated login carrying the persisted version.
                try: connection.shutdown(socket.SHUT_RDWR)
                except OSError: pass
                connection.close()
            except Exception as error:
                try: emit("ota_fail", err=str(error))
                except Exception: pass
                log(f"[{self.id}] simulated OTA failed: {error}")
            finally:
                self.ota_lock.release()
        threading.Thread(target=upgrade, daemon=True).start()

    # ---- main loop with auto-reconnect ----
    def run(self):
        backoff = 2
        while True:
            try:
                self._conn()
                backoff = 2
            except Exception as e:
                log(f"[{self.id}] disconnected: {type(e).__name__} {e} — reconnect in {backoff}s")
                time.sleep(backoff)
                backoff = min(backoff * 2, 30)

    def _conn(self):
        s = ws_connect(PORT)
        self.s = s
        session = os.urandom(12).hex()
        ws_send(s, {"type": "login", "device_id": self.id,
                    "secret": self.meta["secret"], "session": session, "fw": self.meta["fw"],
                    "factory_reset": not self.meta["secret"]})
        m = ws_recv(s)
        if m["type"] == "login_err":
            if m.get("error") in ("bad_secret", "secret_required", "factory_reset"):
                ws_send(s, {"type": "login", "device_id": self.id, "secret": "",
                            "fw": self.meta["fw"], "factory_reset": True})
                m = ws_recv(s)
        assert m["type"] == "login_ok", m
        if m.get("secret"):
            self.meta["secret"] = m["secret"]; self.save_meta()
        def _send(o):
            with self.wmu: ws_send(s, o)
        self.send = _send
        self.send({"type": "bind_req"})
        log(f"[{self.id}] online")
        last_hb = 0
        rxname, rxfps, rxframes = None, 12, []
        while True:
            if time.time() - last_hb > 15:
                self.send({"type": "heartbeat", "fw": self.meta["fw"], "ip": "10.9.9.9",
                           "rssi": -47 - random.randint(0, 8),
                           "top": 41.0 + random.random(), "bot": 38.5,
                           "playing": self.playing or "",
                           "uptime": int(time.time() - self.t0)})
                last_hb = time.time()
            try: m = ws_recv(s, timeout=5, wmu=self.wmu)
            except socket.timeout: continue
            if isinstance(m, bytes):
                if rxname is not None: rxframes.append(m)
                continue
            t = m.get("type")
            if t == "bind_code":
                log(f"[{self.id}] bind code: {m.get('code')}")
            elif t == "cmd":
                out, ok = self.exec_cmd(m.get("cmd", ""), m.get("arg", ""))
                self.send({"type": "rsp", "id": m["id"], "ok": ok, "out": out})
            elif t == "video_start":
                rxname, rxfps, rxframes = m["name"], m.get("fps", 12), []
                if "." not in rxname: rxname += ".bin"
            elif t == "video_end" and rxname:
                self.store(rxname, rxframes)
                self.send({"type": "event", "event": "video_stored",
                           "data": {"name": rxname, "frames": len(rxframes)}})
                log(f"[{self.id}] stored {rxname} ({len(rxframes)}f)")
                rxname, rxframes = None, []
            elif t == "video_pull":
                threading.Thread(target=self.serve_pull, args=(m,), daemon=True).start()
            elif t == "wifi":
                self.set_wifi(m.get("aps") or [])
            elif t == "ota":
                self.start_ota(m)
            # draw/frame: accepted silently like a real display

if __name__ == "__main__":
    os.makedirs(STATEDIR, exist_ok=True)
    devs = [FarmDev(f"{PREFIX}{i+1:02d}") for i in range(COUNT)]
    for d in devs: d.start()
    log(f"farm up: {COUNT} devices ({PREFIX}01..{PREFIX}{COUNT:02d}) → :{PORT}")
    while True: time.sleep(60)
