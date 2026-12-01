let unauthorizedHandler = null;

export function setUnauthorizedHandler(fn) {
  unauthorizedHandler = typeof fn === "function" ? fn : null;
}

export function onUnauthorized() {
  if (unauthorizedHandler) unauthorizedHandler();
}

export async function request(method, path, body) {
  const headers = { "X-Requested-With": "tigerAgent-web" };
  const opts = /** @type {RequestInit} */ ({ method, headers, credentials: "same-origin" });
  if (body !== undefined && body !== null) {
    headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(path, opts);
  } catch (e) {
    throw new Error("HTTP 请求失败: " + (e && e.message ? e.message : String(e)));
  }
  if (res.status === 401) {
    onUnauthorized();
  }
  const text = await res.text();
  if (!res.ok) {
    throw new Error("HTTP " + res.status + " " + method + " " + path + ": " + text);
  }
  if (!text) return {};
  try {
    return JSON.parse(text);
  } catch (_) {
    return {};
  }
}
