const CSRF_HEADER = { "X-Requested-With": "tigerAgent-web" };

function parseToken(input) {
  if (input && typeof input === "object") return String(input.token || "").trim();
  return String(input || "").trim();
}

export async function getSession() {
  const res = await fetch("/web/api/session", { credentials: "same-origin" });
  if (res.status === 401) return null;
  if (!res.ok) throw new Error("HTTP " + res.status + " GET /web/api/session");
  return res.json();
}

export const get = getSession;

export async function login(input) {
  const token = parseToken(input);
  if (!token) throw new Error("请填写 token");
  const res = await fetch("/web/api/login", {
    method: "POST",
    credentials: "same-origin",
    headers: Object.assign({ "Content-Type": "application/json" }, CSRF_HEADER),
    body: JSON.stringify({ token: token }),
  });
  const text = await res.text();
  let data = {};
  try { data = text ? JSON.parse(text) : {}; } catch (_) {}
  if (!res.ok) throw new Error(data.error || ("HTTP " + res.status + " POST /web/api/login"));
  return data;
}

export async function logout() {
  await fetch("/web/api/logout", {
    method: "POST",
    credentials: "same-origin",
    headers: CSRF_HEADER,
  });
}
