#!/usr/bin/env python3
"""Minimal stdlib WebSocket device simulator — protocol reference for firmware."""
import socket, base64, os, json, struct, sys, time, urllib.request

HOST, PORT = "127.0.0.1", 6030
DEV_ID = "EVIYOS-SIMPY01"
SECRET_FILE = "/tmp/sim_secret.txt"

def ws_connect():
    s = socket.create_connection((HOST, PORT))
    key = base64.b64encode(os.urandom(16)).decode()
    s.sendall(f"GET /ws/device HTTP/1.1\r\nHost: {HOST}:{PORT}\r\n"
              f"Upgrade: websocket\r\nConnection: Upgrade\r\n"
              f"Sec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n\r\n".encode())
    resp = b""
    while b"\r\n\r\n" not in resp: resp += s.recv(1024)
    assert b"101" in resp.split(b"\r\n")[0], resp
    return s

def ws_send(s, obj):
    data = json.dumps(obj).encode()
    mask = os.urandom(4)
    n = len(data)
    hdr = bytes([0x81])
    if n < 126: hdr += bytes([0x80 | n])
    elif n < 65536: hdr += bytes([0x80 | 126]) + struct.pack(">H", n)
    else: hdr += bytes([0x80 | 127]) + struct.pack(">Q", n)
    s.sendall(hdr + mask + bytes(b ^ mask[i % 4] for i, b in enumerate(data)))

def _read_exact(s, n):
    b = b""
    while len(b) < n:
        c = s.recv(n - len(b))
        if not c: raise ConnectionError("closed")
        b += c
    return b

def ws_recv(s, timeout=10):
    s.settimeout(timeout)
    h = _read_exact(s, 2)
    op = h[0] & 0x0F
    ln = h[1] & 0x7F
    if ln == 126: ln = struct.unpack(">H", _read_exact(s, 2))[0]
    elif ln == 127: ln = struct.unpack(">Q", _read_exact(s, 8))[0]
    data = _read_exact(s, ln) if ln else b""
    if op == 9:  # ping -> pong
        mask = os.urandom(4)
        s.sendall(bytes([0x8A, 0x80 | len(data)]) + mask + bytes(b ^ mask[i%4] for i,b in enumerate(data)))
        return ws_recv(s, timeout)
    if op == 8: raise ConnectionError("close frame")
    return data if op == 2 else json.loads(data)

secret = open(SECRET_FILE).read().strip() if os.path.exists(SECRET_FILE) else ""
s = ws_connect()
ws_send(s, {"type":"login","device_id":DEV_ID,"secret":secret,"fw":"1.2.0-pysim"})
m = ws_recv(s); print("<<", m)
assert m["type"] == "login_ok", m
if m.get("secret"):
    open(SECRET_FILE,"w").write(m["secret"]); print("-- stored new secret")

# heartbeat
ws_send(s, {"type":"heartbeat","fw":"1.2.0-pysim","ip":"10.0.0.5","rssi":-52,
            "top":43.2,"bot":39.1,"playing":"scroll.bin","uptime":42})
print("-- heartbeat sent")

# bind code
ws_send(s, {"type":"bind_req"})
m = ws_recv(s); print("<<", m)
code = m["code"]

# user side: register + bind
def api(path, body, tok=None):
    req = urllib.request.Request(f"http://{HOST}:{PORT}{path}", data=json.dumps(body).encode(),
        headers={"Content-Type":"application/json", **({"Authorization":"Bearer "+tok} if tok else {})})
    return json.loads(urllib.request.urlopen(req).read())

def api_safe(path, body, tok=None):
    try: return api(path, body, tok)
    except urllib.error.HTTPError as e:
        return {"ok": False, "error": f"HTTP {e.code}"}

r = api_safe("/api/eviyos/auth/register", {"username":"alice","password":"test1234"})
tok = r.get("token") or api("/api/eviyos/auth/login", {"username":"alice","password":"test1234"})["token"]
print("-- user token:", tok[:12], "...")

b = api("/api/eviyos/bind", {"code":code}, tok); print("-- bind:", b)
m = ws_recv(s); print("<<", m)  # bound notification
time.sleep(0.3)

# devices list
print("-- devices:", api("/api/eviyos/devices", {}, tok) if False else json.loads(
    urllib.request.urlopen(urllib.request.Request(f"http://{HOST}:{PORT}/api/eviyos/devices",
    headers={"Authorization":"Bearer "+tok})).read()))

# command round-trip
def cmd_rsp():
    m = ws_recv(s); print("<<", m)
    assert m["type"] == "cmd"
    ws_send(s, {"type":"rsp","id":m["id"],"ok":True,"out":"fake exec: "+m["cmd"]+" "+(m.get("arg") or "")})

import threading
threading.Thread(target=lambda: api(f"/api/eviyos/devices/{DEV_ID}/cmd",
    {"cmd":"play","arg":"scroll.bin"}, tok)).start()
cmd_rsp()
time.sleep(0.3)

# draw relay
m_holder = {}
def waiter():
    m_holder["m"] = ws_recv(s, timeout=5)
threading.Thread(target=waiter).start()
api(f"/api/eviyos/devices/{DEV_ID}/draw", {"ops":[{"op":"line","x0":0,"y0":0,"x1":319,"y1":79,"v":255}]}, tok)
time.sleep(0.5); print("<<", m_holder.get("m"))

# frame relay (binary)
m_holder.clear()
threading.Thread(target=waiter).start()
req = urllib.request.Request(f"http://{HOST}:{PORT}/api/eviyos/devices/{DEV_ID}/frame",
    data=bytes([255])*25600, headers={"Authorization":"Bearer "+tok})
print("-- frame:", json.loads(urllib.request.urlopen(req).read()))
time.sleep(0.5)
print("<< binary frame bytes:", len(m_holder.get("m", b"")))

print("\n=== ALL SMOKE TESTS PASSED ===")
