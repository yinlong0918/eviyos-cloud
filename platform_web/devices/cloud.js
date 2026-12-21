"use strict";

const GenlynCloud = (() => {
  const messages = new Map(Object.entries({
    "invalid credentials": "账号或密码错误",
    "username taken": "该账号已注册",
    "not an HDMI screen": "请核对 HDMI 小板的设备编号或绑定码",
    "device not registered": "该设备尚未接入当前环境",
    "invalid or expired code": "绑定码无效或已过期",
    "device not bound to this user": "当前账号未绑定该设备",
    "device offline or transport unavailable": "设备已离线或连接中断",
    "device response timeout": "设备响应超时，请先刷新状态",
    "device busy": "设备正在执行其他操作，请稍后重试",
  }));

  function describe(d) {
    if (d.fw !== "hdmi-v1" && !(Array.isArray(d.capabilities) && d.capabilities.includes("hdmi_v1"))) return null;
    return {
      id: d.device_id, kind: "hdmi",
      name: d.name || "HDMI 小板",
      fw: d.fw || "", online: !!d.online,
      simulated: !!d.simulated || /^sim_/i.test(d.device_id),
      playing: d.playing || d.telemetry?.playing || "",
      rssi: d.rssi || d.telemetry?.rssi || 0,
    };
  }

  function endpoint(id) {
    if (!id || id === "." || id === ".." || /[\/\\?#\x00-\x1f]/.test(id)) throw new Error("设备编号无效");
    return "/devices/" + encodeURIComponent(id);
  }

  function transport({ token }, { fetch: send = globalThis.fetch, expired = () => {} } = {}) {
    const lifetime = new AbortController();
    async function request(path, body) {
      const controller = new AbortController();
      const abort = () => controller.abort();
      if (lifetime.signal.aborted) throw new Error("会话已结束");
      lifetime.signal.addEventListener("abort", abort, { once: true });
      const timer = setTimeout(abort, 22000);
      const headers = { Accept: "application/json" };
      if (body) headers["Content-Type"] = "application/json";
      if (token) headers.Authorization = "Bearer " + token;
      try {
        const response = await send((path.startsWith("/auth/") ? "/api/eviyos" : "/api/hdmi") + path, {
          method: body ? "POST" : "GET", headers, body: JSON.stringify(body),
          signal: controller.signal, redirect: "error", cache: "no-store", credentials: "omit",
        });
        if (token && response.status === 401 && !lifetime.signal.aborted) {
          lifetime.abort();
          expired();
          throw new Error("登录已过期，请重新登录");
        }
        const data = await response.json().catch(() => null);
        if (!response.ok || data?.ok !== true) {
          const detail = data?.error || data?.out || data?.raw;
          throw new Error(messages.get(detail) || detail || "云端返回异常，请检查 API 路径（HTTP " + response.status + "）");
        }
        return data;
      } catch (error) {
        if (error.name === "AbortError") throw new Error("请求已取消或超时，请核对设备状态");
        if (error instanceof TypeError) throw new Error("无法连接云端，请检查网络和服务地址");
        throw error;
      } finally {
        clearTimeout(timer);
        lifetime.signal.removeEventListener("abort", abort);
      }
    }
    return { request, close: () => lifetime.abort() };
  }

  async function signIn(username, password, register, options) {
    username = username.trim();
    if (!username || !password) throw new Error("请填写账号和密码");
    const { request } = transport({}, options);
    const response = await request(register ? "/auth/register" : "/auth/login", { username, password });
    if (!response.token) throw new Error("云端未返回登录凭证");
    return { username: response.username || username, token: response.token };
  }

  function client(session, options) {
    if (!session.token) throw new Error("请先登录");
    const { request, close } = transport(session, options);

    async function query(device, cmd, args) {
      if (device?.kind !== "hdmi") throw new Error("仅支持 HDMI 小板");
      const result = await request(endpoint(device.id) + "/cmd", { cmd, arg: JSON.stringify(args) });
      const out = result.out || "";
      if (/^\s*Error:/i.test(out)) throw new Error(out.trim());
      try { return JSON.parse(out); }
      catch { throw new Error("HDMI 小板返回的数据格式异常"); }
    }

    async function screenCommand(device, op, args) {
      const until = Date.now() + 35000;
      let result = await query(device, op, args);
      const id = result.request_id;
      // Long HDMI operations exceed the 15s cloud command window. Only poll the receipt.
      for (let count = 0; result.phase !== "completed"; count++) {
        if (!id || !["queued", "accepted"].includes(result.phase) || Date.now() >= until || count >= 10) {
          throw new Error("操作尚未确认，请刷新设备状态");
        }
        result = await query(device, "hdmi.result", { request_id: id });
        if (result.request_id !== id) throw new Error("设备回执不匹配");
      }
      if (!result.ok) throw new Error(result.message || result.code || "小板操作失败");
      return result.data;
    }

    async function files(d, path = "/", cursor = 0) {
      const result = await screenCommand(d, "fs.list", { path, cursor, limit: 20 });
      if (!Array.isArray(result?.items)) throw new Error("未收到目录列表");
      return {
        items: result.items.map(f => ({
          ...f, unsupported: f.kind !== "directory" && !["mp4", "bmp"].includes(f.media),
        })),
        next: result.next_cursor ?? null,
      };
    }

    async function state(d) {
      const s = await query(d, "hdmi.state", {});
      if (!s?.player) throw new Error("等待小板上报状态");
      return { ...s.player, source: s.display_mode, activeSource: s.active_source, sdReady: s.sd_ready, usbConnected: s.usb_connected };
    }

    async function execute(d, op, args = {}) {
      if (!["player.play", "player.pause", "player.resume", "player.stop", "player.loop", "player.seek", "source.set"].includes(op))
        throw new Error("小板不支持该操作");
      return screenCommand(d, op, args);
    }

    return {
      devices: async () => (await request("/devices")).devices.map(describe).filter(Boolean),
      bind: (value, byCode) => request("/bind", byCode ? { code: value } : { device_id: value }),
      files, state, execute, close,
    };
  }
  return { signIn, describe, client };
})();
if (typeof module !== "undefined") module.exports = GenlynCloud;
