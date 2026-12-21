"use strict";

(() => {
  const $ = id => document.getElementById(id);
  const storageKey = "genlyn.6035.session";
  const labels = {
    playing: "播放中", paused: "已暂停", stopped: "已停止", idle: "待机", ended: "播放结束",
    loading: "加载中", error: "播放异常", suspended: "USB 显示中",
  };
  const modes = { auto: "自动", sd: "SD 卡", usb: "USB" };
  let client, devices = [], view, register = false;
  let listRequest, listTimer, stateTimer, toastTimer;
  const node = (tag, cls, text) => {
    const el = document.createElement(tag);
    if (cls) el.className = cls;
    if (text != null) el.textContent = text;
    return el;
  };
  function icon(name) {
    const ns = "http://www.w3.org/2000/svg";
    const svg = document.createElementNS(ns, "svg");
    const use = document.createElementNS(ns, "use");
    use.setAttribute("href", "#i-" + name);
    svg.setAttribute("aria-hidden", "true");
    svg.append(use);
    return svg;
  }
  function notice(message) {
    clearTimeout(toastTimer);
    $("notice").textContent = message;
    $("notice").hidden = false;
    toastTimer = setTimeout(() => { $("notice").hidden = true; }, 2500);
  }
  function toggleMenu(open) {
    document.body.classList.toggle("drawer", open);
    $("open-menu").setAttribute("aria-expanded", String(open));
  }
  $("open-menu").onclick = () => toggleMenu(true);
  $("close-menu").onclick = $("shade").onclick = () => toggleMenu(false);
  document.addEventListener("keydown", e => {
    if (e.key === "Escape") toggleMenu(false);
  });
  function endSession(reason = "") {
    client?.close();
    clearInterval(listTimer);
    clearInterval(stateTimer);
    clearTimeout(toastTimer);
    client = view = listRequest = null;
    devices = [];
    toggleMenu(false);
    if ($("bind-dialog").open) $("bind-dialog").close();
    $("console").hidden = $("notice").hidden = true;
    $("welcome").hidden = false;
    $("auth-error").textContent = reason;
    $("password").value = "";
    try { sessionStorage.removeItem(storageKey); } catch {}
  }
  function start(session) {
    client = GenlynCloud.client(session, { expired: () => endSession("登录已过期，请重新登录") });
    $("welcome").hidden = true;
    $("console").hidden = false;
    $("user").textContent = session.username;
    $("panel").hidden = $("empty-bind").hidden = true;
    $("empty").hidden = false;
    $("empty-title").textContent = "正在读取设备…";
    $("empty-tip").textContent = $("list-error").textContent = $("device-search").value = "";
    renderDevices();
    refreshList();
    listTimer = setInterval(() => { if (!document.hidden) refreshList(); }, 5000);
    stateTimer = setInterval(() => {
      if (!document.hidden && view?.device.online && !view.busy && !view.dragging &&
          Date.now() - view.lastRead >= 1900) {
        readState(view);
      }
    }, 1000);
  }

  $("register").onclick = () => {
    register = !register;
    $("auth-title").textContent = register ? "创建云端账号" : "登录云端账号";
    $("submit-auth").textContent = register ? "注册并登录" : "登录";
    $("register").textContent = register ? "返回登录" : "注册账号";
    $("password").autocomplete = register ? "new-password" : "current-password";
    $("auth-error").textContent = $("password").value = "";
  };
  $("auth-form").onsubmit = async event => {
    event.preventDefault();
    if ($("submit-auth").disabled) return;
    $("auth-error").textContent = "";
    const fields = Array.from(event.currentTarget.elements);
    fields.forEach(el => el.disabled = true);
    try {
      const session = await GenlynCloud.signIn($("username").value, $("password").value, register);
      try { sessionStorage.setItem(storageKey, JSON.stringify(session)); } catch {}
      $("password").value = "";
      start(session);
    } catch (e) { $("auth-error").textContent = e.message; }
    finally { fields.forEach(el => el.disabled = false); }
  };
  $("logout").onclick = () => endSession();
  $("bind").onclick = $("empty-bind").onclick = () => {
    $("bind-error").textContent = $("binding").value = "";
    $("bind-dialog").showModal();
    $("binding").focus();
  };
  $("cancel-bind").onclick = () => $("bind-dialog").close();
  $("binding-type").onchange = () => {
    $("binding").value = "";
    $("binding").placeholder = $("binding-type").value === "code" ? "输入绑定码" : "输入完整的 HDMI 设备编号";
  };
  $("bind-form").onsubmit = async event => {
    event.preventDefault();
    const value = $("binding").value.trim(), current = client;
    if (!value || $("submit-bind").disabled) return;
    $("submit-bind").disabled = true;
    $("bind-error").textContent = "";
    try {
      const result = await client.bind(value, $("binding-type").value === "code");
      if (current !== client) return;
      $("bind-dialog").close();
      $("device-search").value = "";
      notice("已绑定 HDMI 小板");
      if (listRequest) await listRequest;
      if (current === client) await refreshList(result.device_id);
    } catch (e) { $("bind-error").textContent = e.message; }
    finally { $("submit-bind").disabled = false; }
  };

  function renderDevices() {
    $("total").textContent = devices.length;
    const q = $("device-search").value.trim().toLowerCase();
    const list = devices.filter(d => (d.name + " " + d.id + " " + d.kind).toLowerCase().includes(q));
    const fragment = document.createDocumentFragment();
    for (const online of [true, false]) {
      const group = list.filter(d => d.online === online);
      if (!group.length) continue;
      fragment.append(node("div", "group", (online ? "在线" : "离线") + " · " + group.length));
      for (const d of group) {
        const button = node("button", "device");
        button.setAttribute("aria-current", String(d.id === view?.device.id));
        button.dataset.id = d.id;
        button.title = d.name + " · " + d.id;
        const image = node("span", "type-icon");
        image.append(icon("screen"));
        const info = node("span", "device-info");
        info.append(node("strong", "", d.name), node("small", "", d.id));
        button.append(image, info, node("span", online ? "dot live" : "dot"));
        button.onclick = () => { toggleMenu(false); select(d); };
        fragment.append(button);
      }
    }
    if (!list.length && q) fragment.append(node("p", "group", "没有匹配的设备"));
    $("devices").replaceChildren(fragment);
  }
  $("device-search").oninput = renderDevices;
  $("refresh-list").onclick = () => refreshList();

  function refreshList(preferred) {
    if (listRequest || !client) return listRequest;
    const current = client;
    $("refresh-list").disabled = true;
    listRequest = client.devices().then(items => {
      if (client !== current) return;
      $("list-error").textContent = "";
      const changed = items.length !== devices.length || items.some((d,i) =>
        ["id","online","name"].some(k => d[k] !== devices[i]?.[k]));
      devices = items;
      const next = devices.find(d => d.id === (preferred || view?.device.id)) ||
        devices.find(d => d.online) || devices[0];
      if (!next) {
        view = null;
        $("panel").hidden = true;
        $("empty").hidden = false;
        $("empty-title").textContent = "尚未绑定 HDMI 小板";
        $("empty-tip").textContent = "请输入设备编号或绑定码。";
        $("empty-bind").hidden = false;
      } else if (!view || next.id !== view.device.id || next.online !== view.device.online) {
        select(next);
      } else {
        view.device = next;
        heading(next);
      }
      if (changed) renderDevices();
    }).catch(e => {
      if (client !== current) return;
      $("list-error").textContent = e.message;
      if (!view) {
        $("empty-title").textContent = "无法读取设备";
        $("empty-tip").textContent = e.message + "，稍后自动重试。";
        $("empty-bind").hidden = true;
      }
    }).finally(() => {
      if (client === current) { listRequest = null; $("refresh-list").disabled = false; }
    });
    return listRequest;
  }

  function heading(d) {
    $("device-name").textContent = d.name;
    $("metadata").textContent = [
      d.id, "HDMI",
      d.online && d.rssi && d.rssi + " dBm", d.simulated && "模拟设备",
    ].filter(Boolean).join("   ·   ");
    $("online").classList.toggle("live", d.online);
    $("online").textContent = d.online ? "在线" : "离线";
    $("refresh").disabled = !d.online;
  }
  function select(d) {
    const v = view = {
      device: d, items: [], path: "/", next: null, lastRead: 0, busy: false,
      dragging: false, player: null, reading: null, ready: false,
    };
    heading(d);
    renderDevices();
    $("panel").hidden = false;
    $("empty").hidden = true;
    $("offline").hidden = d.online;
    $("controls").hidden = !d.online;
    if (!d.online) return;
    $("file-search").value = $("play-error").textContent = $("command-error").textContent = $("files-error").textContent = "";
    $("modes").replaceChildren(...Object.entries(modes).map(([key, label]) => {
      const btn = node("button", "", label);
      btn.dataset.mode = key;
      btn.onclick = () => execute("source.set", { mode: key });
      return btn;
    }));
    renderPlayer(v);
    renderFiles(v);
    // Serialize commands for firmware with a single execution slot.
    exclusive(v, async () => {
      await readState(v);
      if (v === view) await load(v, "/");
    });
  }

  function clock(ms) {
    const sec = Math.max(0, Math.floor(ms / 1000));
    return String(Math.floor(sec / 60)).padStart(2, "0") + ":" + String(sec % 60).padStart(2, "0");
  }
  function fact(image, text, value, good = false) {
    const row = node("div", "fact");
    row.append(icon(image), node("span", "", text), node("strong", good ? "good" : "", value));
    return row;
  }
  function timeline(position, total) {
    const seek = $("seek");
    seek.max = Math.max(1, total);
    seek.value = position;
    seek.style.setProperty("--pct", (total ? Math.min(100, 100 * position / total) : 0) + "%");
    $("elapsed").textContent = clock(position);
    $("duration").textContent = !total ? "—" : clock(total);
    seek.setAttribute("aria-valuetext", $("elapsed").textContent);
  }
  function renderPlayer(v) {
    const p = v.player || {};
    const current = p.path || "";
    $("play-status").textContent = labels[p.state] || (v.ready ? "状态不可用" : "读取中");
    $("play-status").parentElement.classList.toggle("playing", p.state === "playing");
    $("file-name").textContent = current.split("/").pop() || (v.ready ? "尚未选择内容" : "读取播放状态…");
    $("file-name").title = current;
    $("file-path").textContent = current ? "SD 卡  ·  " + (current.slice(0, current.lastIndexOf("/") + 1) || "/") : "从下方媒体列表选择文件";
    if (!v.dragging) timeline(p.position_ms || 0, p.duration_ms || 0);
    const paused = p.state === "paused";
    $("toggle").replaceChildren(icon(paused ? "play" : "pause"));
    $("toggle").title = paused ? "继续播放" : "暂停";
    $("toggle").setAttribute("aria-label", $("toggle").title);
    $("loop").setAttribute("aria-pressed", String(!!p.loop));
    for (const button of $("modes").children) {
      button.setAttribute("aria-pressed", String(button.dataset.mode === p.source));
    }
    const yesNo = (value, yes, no) => value == null ? "—" : value ? yes : no;
    $("facts").replaceChildren(
      fact("screen", "当前输出", { usb: "USB", sd: "SD 卡" }[p.activeSource] || "—"),
      fact("sd", "SD 卡", yesNo(p.sdReady, "已就绪", "未就绪"), p.sdReady),
      fact("usb", "USB 连接", yesNo(p.usbConnected, "已连接", "未连接"), p.usbConnected),
    );
    lockControls(v);
  }

  function lockControls(v) {
    const p = v.player || {}, disabled = v.busy || !v.ready;
    $("controls").setAttribute("aria-busy", String(v.busy));
    for (const b of document.querySelectorAll("[data-op],#modes button")) b.disabled = disabled;
    $("toggle").disabled = disabled || !["playing","paused"].includes(p.state);
    $("seek").disabled = disabled || !p.duration_ms || !p.seekable;
    $("refresh").disabled = $("refresh-files").disabled = $("more").disabled = v.busy;
    for (const b of document.querySelectorAll("#files button,#path button")) b.disabled = v.busy || b.hasAttribute("data-unsupported");
  }

  function readState(v) {
    if (v.reading) return v.reading;
    v.reading = client.state(v.device).then(p => {
      if (v !== view) return;
      const changed = p.path !== v.player?.path || p.state !== v.player?.state;
      v.player = p;
      v.ready = true;
      $("play-error").textContent = p.error || "";
      renderPlayer(v);
      if (changed) renderFiles(v);
    }).catch(e => {
      if (v !== view) return;
      v.ready = false;
      $("play-status").textContent = "状态不可用";
      $("play-status").parentElement.classList.remove("playing");
      $("play-error").textContent = e.message;
      lockControls(v);
    }).finally(() => { v.lastRead = Date.now(); v.reading = null; });
    return v.reading;
  }

  async function exclusive(v, task) {
    if (v !== view || v.busy || !v.device.online) return;
    v.busy = true;
    lockControls(v);
    try {
      if (v.reading) await v.reading;
      if (v === view) await task();
    } catch (e) {
      if (v === view) $("command-error").textContent = e.message;
    } finally {
      v.busy = false;
      if (v === view) lockControls(v);
    }
  }
  function execute(op, args = {}) {
    const v = view;
    return exclusive(v, async () => {
      $("command-error").textContent = "";
      try { await client.execute(v.device, op, args); }
      finally { if (v === view) await readState(v); }
    });
  }
  $("refresh").onclick = () => exclusive(view, () => {
    $("command-error").textContent = "";
    return readState(view);
  });
  for (const b of document.querySelectorAll("[data-op]")) {
    b.onclick = () => {
      const action = b.dataset.op, p = view.player;
      if (action === "toggle") return execute(p.state === "paused" ? "player.resume" : "player.pause");
      if (action === "loop") return execute("player.loop", { enabled: !p.loop });
      return execute("player." + action);
    };
  }
  $("seek").oninput = e => {
    view.dragging = true;
    timeline(Number(e.target.value), view.player.duration_ms);
  };
  $("seek").onchange = e => {
    view.dragging = false;
    if (view.player?.seekable) execute("player.seek", {
      position_ms: Math.min(Number(e.target.value), view.player.duration_ms - 1),
    });
  };
  $("seek").onpointercancel = $("seek").onblur = () => { if (view) view.dragging = false; };

  function size(bytes) {
    if (!Number.isFinite(bytes)) return "—";
    const units = ["B", "KB", "MB", "GB"];
    let i = 0;
    while (bytes >= 1024 && i < 3) { bytes /= 1024; i++; }
    return bytes.toFixed(i ? 1 : 0) + " " + units[i];
  }
  function browse(path, more = false) {
    const v = view;
    return exclusive(v, () => load(v, path, more));
  }
  async function load(v, path, more = false) {
    $("files-error").textContent = "";
    $("files-empty").textContent = v.items.length ? "" : "正在读取文件…";
    try {
      const page = await client.files(v.device, path, more ? v.next : 0);
      if (v !== view) return;
      if (path !== v.path) $("file-search").value = "";
      v.path = path;
      v.items = more ? v.items.concat(page.items) : page.items;
      v.next = page.next;
    } catch (e) {
      if (v === view) $("files-error").textContent = e.message;
    }
    if (v === view) renderFiles(v);
  }
  function renderFiles(v) {
    const dirs = v.path.split("/").filter(Boolean);
    $("path").replaceChildren();
    ["SD 卡", ...dirs].forEach((label, i) => {
      const button = node("button", "", label);
      button.onclick = () => browse("/" + dirs.slice(0, i).join("/"));
      if (i) $("path").append(icon("forward"));
      $("path").append(button);
    });
    const q = $("file-search").value.toLowerCase().trim();
    const items = v.items.filter(f => f.name.toLowerCase().includes(q));
    $("file-count").textContent = items.length;
    $("more").hidden = v.next == null;
    $("files-empty").textContent = items.length || $("files-error").textContent ? "" :
      q ? "未找到匹配的文件" : v.busy && !v.ready ? "正在读取文件…" : "此处没有媒体文件";
    const fragment = document.createDocumentFragment();
    for (const f of items) {
      const dir = f.kind === "directory";
      const current = !dir && f.path === v.player?.path && ["playing","paused"].includes(v.player.state);
      const row = node("tr", current ? "current" : "");
      const file = node("button", "filename"), action = node("button", "action");
      const image = dir ? "folder" : f.media === "bmp" ? "image" : "video";
      const thumb = node("span", "type-icon " + image);
      thumb.append(icon(image));
      file.append(thumb, node("span", "", f.name));
      file.title = f.path;
      file.onclick = action.onclick = () => {
        if (v !== view || f.unsupported) return;
        if (dir) return browse(f.path);
        return execute("player.play", { path: f.path, loop: true });
      };
      if (f.unsupported) file.dataset.unsupported = "";
      const title = node("td"), operation = node("td");
      title.append(file);
      if (f.unsupported) operation.textContent = "不支持";
      else if (current) {
        operation.append(node("span", "current-label", labels[v.player.state]));
        file.title = "重新播放 " + f.name;
      } else {
        action.append(icon(dir ? "forward" : "play"), dir ? "打开" : "播放");
        action.setAttribute("aria-label", (dir ? "打开 " : "播放 ") + f.name);
        operation.append(action);
      }
      row.append(title, node("td", "", dir ? "文件夹" : (f.media || "其他").toUpperCase()),
        node("td", "", dir ? "—" : size(f.bytes)), operation);
      fragment.append(row);
    }
    $("files").replaceChildren(fragment);
    lockControls(v);
  }
  $("file-search").oninput = () => renderFiles(view);
  $("refresh-files").onclick = () => browse(view.path);
  $("more").onclick = () => browse(view.path, true);
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden && client) refreshList();
  });

  let saved = null;
  try { saved = JSON.parse(sessionStorage.getItem(storageKey)); } catch {}
  if (saved?.token) start(saved);
  else $("welcome").hidden = false;
})();
