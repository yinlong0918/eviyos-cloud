#!/usr/bin/env python3
"""Generate test .bin videos for the EVIYOS simulator library.
Each .bin = N concatenated 25600-byte frames (320x80, 1 byte/px grayscale).
Writes videos/*.bin + videos/videos.json manifest.
"""
import json, math, os, random

W, H, FRAME = 320, 80, 25600
OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "videos")
os.makedirs(OUT, exist_ok=True)

def buf():
    return bytearray(FRAME)

def px(b, x, y, v):
    x, y = int(x), int(y)
    if 0 <= x < W and 0 <= y < H:
        b[y * W + x] = max(0, min(255, int(v)))

def fill(b, v):
    for i in range(FRAME):
        b[i] = v

FONT = {
    'A':[0x0E,0x11,0x11,0x1F,0x11,0x11,0x11],'B':[0x1E,0x11,0x11,0x1E,0x11,0x11,0x1E],
    'C':[0x0E,0x11,0x10,0x10,0x10,0x11,0x0E],'D':[0x1E,0x11,0x11,0x11,0x11,0x11,0x1E],
    'E':[0x1F,0x10,0x10,0x1E,0x10,0x10,0x1F],'F':[0x1F,0x10,0x10,0x1E,0x10,0x10,0x10],
    'G':[0x0E,0x11,0x10,0x17,0x11,0x11,0x0F],'H':[0x11,0x11,0x11,0x1F,0x11,0x11,0x11],
    'I':[0x0E,0x04,0x04,0x04,0x04,0x04,0x0E],'J':[0x07,0x02,0x02,0x02,0x02,0x12,0x0C],
    'K':[0x11,0x12,0x14,0x18,0x14,0x12,0x11],'L':[0x10,0x10,0x10,0x10,0x10,0x10,0x1F],
    'M':[0x11,0x1B,0x15,0x15,0x11,0x11,0x11],'N':[0x11,0x19,0x15,0x13,0x11,0x11,0x11],
    'O':[0x0E,0x11,0x11,0x11,0x11,0x11,0x0E],'P':[0x1E,0x11,0x11,0x1E,0x10,0x10,0x10],
    'Q':[0x0E,0x11,0x11,0x11,0x15,0x12,0x0D],'R':[0x1E,0x11,0x11,0x1E,0x14,0x12,0x11],
    'S':[0x0F,0x10,0x10,0x0E,0x01,0x01,0x1E],'T':[0x1F,0x04,0x04,0x04,0x04,0x04,0x04],
    'U':[0x11,0x11,0x11,0x11,0x11,0x11,0x0E],'V':[0x11,0x11,0x11,0x11,0x11,0x0A,0x04],
    'W':[0x11,0x11,0x11,0x15,0x15,0x1B,0x11],'X':[0x11,0x11,0x0A,0x04,0x0A,0x11,0x11],
    'Y':[0x11,0x11,0x0A,0x04,0x04,0x04,0x04],'Z':[0x1F,0x01,0x02,0x04,0x08,0x10,0x1F],
    '0':[0x0E,0x11,0x13,0x15,0x19,0x11,0x0E],'1':[0x04,0x0C,0x04,0x04,0x04,0x04,0x0E],
    '2':[0x0E,0x11,0x01,0x06,0x08,0x10,0x1F],'3':[0x1F,0x02,0x04,0x02,0x01,0x11,0x0E],
    '4':[0x02,0x06,0x0A,0x12,0x1F,0x02,0x02],'5':[0x1F,0x10,0x1E,0x01,0x01,0x11,0x0E],
    '6':[0x06,0x08,0x10,0x1E,0x11,0x11,0x0E],'7':[0x1F,0x01,0x02,0x04,0x08,0x08,0x08],
    '8':[0x0E,0x11,0x11,0x0E,0x11,0x11,0x0E],'9':[0x0E,0x11,0x11,0x0F,0x01,0x02,0x0C],
    ' ':[0]*7,'!':[0x04,0x04,0x04,0x04,0x04,0x00,0x04],'.':[0,0,0,0,0,0x0C,0x0C],
    '-':[0,0,0,0x1F,0,0,0],':':[0,0x0C,0x0C,0,0x0C,0x0C,0],
}

def draw_text(b, text, x, y, v=255, scale=1):
    cx = x
    for ch in text.upper():
        g = FONT.get(ch, FONT[' '])
        for row in range(7):
            bits = g[row]
            for col in range(5):
                if bits & (1 << (4 - col)):
                    for sy in range(scale):
                        for sx in range(scale):
                            px(b, cx + col * scale + sx, y + row * scale + sy, v)
        cx += 6 * scale
    return cx

videos = []

def save(name, fps, frames, desc):
    path = os.path.join(OUT, name + ".bin")
    with open(path, "wb") as f:
        for fr in frames:
            assert len(fr) == FRAME
            f.write(fr)
    videos.append({"name": name, "fps": fps, "frames": len(frames), "desc": desc})
    print(f"{name}: {len(frames)} frames @ {fps}fps")

# 1. scrolling text
def gen_scroll():
    text = "GENLYN EVIYOS HD25 - 320x80 MONO PROJECTOR - "
    tw = len(text) * 12
    frames = []
    total = tw + W
    for i in range(160):
        b = buf()
        off = i * (total / 160)
        draw_text(b, text, int(W - off), 20, 220, scale=2)
        frames.append(bytes(b))
    return frames

# 2. bouncing ball
def gen_bounce():
    frames = []
    x, y, dx, dy = 40.0, 30.0, 5.2, 3.1
    r = 9
    for _ in range(120):
        b = buf()
        x += dx; y += dy
        if x < r or x > W - r: dx = -dx; x = max(r, min(W - r, x))
        if y < r or y > H - r: dy = -dy; y = max(r, min(H - r, y))
        for yy in range(-r, r + 1):
            for xx in range(-r, r + 1):
                d = math.sqrt(xx * xx + yy * yy)
                if d <= r:
                    px(b, x + xx, y + yy, 255 * (1 - d / r) + 60)
        frames.append(bytes(b))
    return frames

# 3. rain
def gen_rain():
    random.seed(7)
    drops = [(random.uniform(0, W), random.uniform(0, H), random.uniform(4, 10)) for _ in range(140)]
    frames = []
    for _ in range(90):
        b = buf()
        for i, (x, y, s) in enumerate(drops):
            y += s
            if y > H: y = -10; x = random.uniform(0, W)
            drops[i] = (x, y, s)
            for t in range(6):
                px(b, x, y - t * 2, 200 - t * 30)
        frames.append(bytes(b))
    return frames

# 4. lissajous wave
def gen_wave():
    frames = []
    for i in range(120):
        b = buf()
        t = i / 120 * 2 * math.pi
        for x in range(W):
            y = H / 2 + math.sin(x / W * 4 * math.pi + t * 3) * 22 * math.sin(t + x / W * math.pi)
            px(b, x, y, 255)
            px(b, x, y + 1, 120)
        frames.append(bytes(b))
    return frames

# 5. radar sweep
def gen_radar():
    frames = []
    cx, cy = W / 2, H / 2
    for i in range(120):
        b = buf()
        ang = i / 120 * 2 * math.pi
        for rr in (12, 24, 36):
            steps = rr * 6
            for s in range(steps):
                a = s / steps * 2 * math.pi
                px(b, cx + math.cos(a) * rr, cy + math.sin(a) * rr * 0.9, 70)
        for d in range(38):
            for k in range(20):
                a = ang - k * 0.03
                px(b, cx + math.cos(a) * d, cy + math.sin(a) * d * 0.9, 230 - k * 10)
        frames.append(bytes(b))
    return frames

# 6. game of life
def gen_life():
    random.seed(3)
    gw, gh = 106, 26  # 3px cells
    grid = [[random.random() < 0.25 for _ in range(gw)] for _ in range(gh)]
    frames = []
    for _ in range(100):
        b = buf()
        ng = [[False] * gw for _ in range(gh)]
        for gy in range(gh):
            for gx in range(gw):
                n = sum(grid[(gy + dy) % gh][(gx + dx) % gw]
                        for dy in (-1, 0, 1) for dx in (-1, 0, 1) if (dy, dx) != (0, 0))
                ng[gy][gx] = n == 3 or (grid[gy][gx] and n == 2)
                if grid[gy][gx]:
                    for yy in range(2):
                        for xx in range(2):
                            px(b, gx * 3 + xx + 1, gy * 3 + yy + 1, 255)
        grid = ng
        frames.append(bytes(b))
    return frames

# 7. equalizer bars
def gen_eq():
    random.seed(11)
    nb = 24
    lvl = [random.uniform(0.2, 0.9) for _ in range(nb)]
    vel = [0.0] * nb
    frames = []
    for i in range(100):
        b = buf()
        for j in range(nb):
            target = 0.5 + 0.5 * math.sin(i / 9 + j * 1.7) * math.cos(i / 13 + j)
            vel[j] += (abs(target) - lvl[j]) * 0.2
            vel[j] *= 0.85
            lvl[j] = max(0.05, min(1.0, lvl[j] + vel[j]))
            bh = int(lvl[j] * (H - 10))
            for y in range(bh):
                v = 255 - int(180 * y / (H - 10))
                for x in range(10):
                    px(b, j * 13 + x + 4, H - 1 - y, v)
        frames.append(bytes(b))
    return frames

# 8. runner (horizontal scanline pulse)
def gen_runner():
    frames = []
    for i in range(90):
        b = buf()
        p = (i * 8) % (W + 60) - 30
        for k in range(30):
            v = int(255 * (1 - k / 30))
            for y in range(H):
                g = 1 - abs(y - H / 2) / (H / 2)
                px(b, p - k, y, v * g)
        frames.append(bytes(b))
    return frames

# 9. plasma
def gen_plasma():
    frames = []
    for i in range(80):
        b = buf()
        t = i / 80 * 2 * math.pi
        for y in range(0, H, 2):
            for x in range(0, W, 2):
                v = (math.sin(x / 18 + t * 2) + math.sin(y / 9 - t) +
                     math.sin((x + y) / 24 + t * 1.5) + math.sin(math.hypot(x - 160, y - 40) / 14 - t * 2))
                g = int(127 + 127 * math.sin(v * math.pi / 4))
                px(b, x, y, g); px(b, x + 1, y, g); px(b, x, y + 1, g); px(b, x + 1, y + 1, g)
        frames.append(bytes(b))
    return frames

# 10. beating heart
def gen_heart():
    HMAP = ["....XX.XX....","...XXXXXXX...","..XXXXXXXXX..","..XXXXXXXXX..",
            "...XXXXXXX...","....XXXXX....",".....XXX.....","......X......"]
    frames = []
    for i in range(60):
        b = buf()
        beat = 1 + 0.28 * max(0, math.sin(i / 60 * 4 * math.pi)) ** 3
        cw = 13 * 7 * beat; chh = 8 * 7 * beat
        ox, oy = (W - cw) / 2, (H - chh) / 2 + 4
        for ry, row in enumerate(HMAP):
            for rx, ch in enumerate(row):
                if ch == 'X':
                    for yy in range(int(7 * beat)):
                        for xx in range(int(7 * beat)):
                            px(b, ox + rx * 7 * beat + xx, oy + ry * 7 * beat + yy, 255)
        frames.append(bytes(b))
    return frames

save("scroll_text", 15, gen_scroll(), "Scrolling GENLYN EVIYOS banner")
save("bouncing_ball", 15, gen_bounce(), "Bouncing ball physics")
save("rain", 15, gen_rain(), "Falling rain drops")
save("sine_wave", 15, gen_wave(), "Lissajous sine wave")
save("radar", 15, gen_radar(), "Radar sweep")
save("game_of_life", 10, gen_life(), "Conway's Game of Life")
save("equalizer", 15, gen_eq(), "Audio equalizer bars")
save("runner", 15, gen_runner(), "Scanline runner pulse")
save("plasma", 12, gen_plasma(), "Plasma interference field")
save("heart", 12, gen_heart(), "Beating heart")

with open(os.path.join(OUT, "videos.json"), "w") as f:
    json.dump(videos, f, indent=1)
print(f"\n{len(videos)} videos written to {OUT}")
