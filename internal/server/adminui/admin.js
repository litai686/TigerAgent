"use strict";

const $ = (id) => document.getElementById(id);
const CSRF_HEADERS = { "X-Requested-With": "tigerAgent-admin" };

let refreshTimer = null;
const revealed = new Set();

async function api(path, options = {}) {
  const res = await fetch(path, {
    credentials: "same-origin",
    ...options,
    headers: {
      "Content-Type": "application/json",
      ...CSRF_HEADERS,
      ...(options.headers || {}),
    },
  });
  let data = {};
  try {
    data = await res.json();
  } catch (_) {
    data = {};
  }
  if (!res.ok) {
    const err = new Error(data.error || "HTTP " + res.status);
    err.status = res.status;
    throw err;
  }
  return data;
}

function showLogin(message) {
  stopRefresh();
  $("dashboard-view").hidden = true;
  $("login-view").hidden = false;
  const box = $("login-error");
  if (message) {
    box.textContent = message;
    box.hidden = false;
  } else {
    box.hidden = true;
  }
}

function showDashboard() {
  $("login-view").hidden = true;
  $("dashboard-view").hidden = false;
  startRefresh();
}

function toast(text, isError) {
  const el = $("toast");
  el.textContent = text;
  el.classList.toggle("error", !!isError);
  el.hidden = false;
  clearTimeout(toast._timer);
  toast._timer = setTimeout(() => {
    el.hidden = true;
  }, 2200);
}

async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
    toast("已复制");
  } catch (_) {
    // clipboard API 需要安全上下文；退回选中复制
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    try {
      document.execCommand("copy");
      toast("已复制");
    } catch (err) {
      toast("复制失败，请手动选择", true);
    }
    ta.remove();
  }
}

function formatUptime(seconds) {
  const s = Math.max(0, Number(seconds) || 0);
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (d > 0) return `${d} 天 ${h} 小时`;
  if (h > 0) return `${h} 小时 ${m} 分钟`;
  if (m > 0) return `${m} 分钟`;
  return `${Math.floor(s)} 秒`;
}

function formatTime(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "—";
  const pad = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function maskToken(token) {
  if (!token) return "";
  if (token.length <= 12) return token;
  return token.slice(0, 6) + "…" + token.slice(-4);
}

function renderState(state) {
  const server = state.server || {};
  $("stat-addr").textContent = server.addr || "—";
  $("stat-version").textContent = `${server.version || "—"} · ${formatUptime(server.uptime_seconds)}`;
  $("stat-connections").textContent = String(server.active_connections ?? 0);
  $("stat-fingerprint").textContent = server.fingerprint || "—";
  $("server-line").textContent = `${server.tls ? "TLS 1.3" : "明文"} · ${server.admin_url || ""}`;

  const tbody = $("token-rows");
  tbody.replaceChildren();
  const tokens = Array.isArray(state.tokens) ? state.tokens : [];
  if (tokens.length === 0) {
    const tr = document.createElement("tr");
    const td = document.createElement("td");
    td.colSpan = 6;
    td.className = "muted";
    td.textContent = "暂无 token";
    tr.appendChild(td);
    tbody.appendChild(tr);
    return;
  }

  for (const tk of tokens) {
    const tr = document.createElement("tr");

    const nameTd = document.createElement("td");
    nameTd.textContent = tk.name || "—";
    tr.appendChild(nameTd);

    const tokenTd = document.createElement("td");
    const tokenValue = document.createElement("span");
    tokenValue.className = "mono";
    tokenValue.textContent = revealed.has(tk.id) ? tk.token : maskToken(tk.token);
    tokenTd.appendChild(tokenValue);
    const toggle = document.createElement("button");
    toggle.type = "button";
    toggle.className = "small";
    toggle.textContent = revealed.has(tk.id) ? "隐藏" : "显示";
    toggle.style.marginLeft = "6px";
    toggle.addEventListener("click", () => {
      if (revealed.has(tk.id)) revealed.delete(tk.id);
      else revealed.add(tk.id);
      renderState(state);
    });
    tokenTd.appendChild(toggle);
    tr.appendChild(tokenTd);

    const createdTd = document.createElement("td");
    createdTd.textContent = formatTime(tk.created_at);
    tr.appendChild(createdTd);

    const lastTd = document.createElement("td");
    lastTd.textContent = formatTime(tk.last_seen);
    if (tk.last_addr) {
      const addr = document.createElement("span");
      addr.className = "mini";
      addr.textContent = tk.last_addr;
      lastTd.appendChild(addr);
    }
    tr.appendChild(lastTd);

    const connTd = document.createElement("td");
    const pill = document.createElement("span");
    pill.className = "pill";
    const dot = document.createElement("span");
    dot.className = "dot" + (tk.active_connections > 0 ? " on" : "");
    pill.appendChild(dot);
    pill.appendChild(document.createTextNode(String(tk.active_connections || 0)));
    connTd.appendChild(pill);
    tr.appendChild(connTd);

    const actionsTd = document.createElement("td");
    actionsTd.className = "actions";

    const copyConn = document.createElement("button");
    copyConn.type = "button";
    copyConn.className = "small";
    copyConn.textContent = "复制连接串";
    copyConn.addEventListener("click", () => copyText(tk.connection));
    actionsTd.appendChild(copyConn);

    const copyToken = document.createElement("button");
    copyToken.type = "button";
    copyToken.className = "small";
    copyToken.textContent = "复制 token";
    copyToken.addEventListener("click", () => copyText(tk.token));
    actionsTd.appendChild(copyToken);

    const del = document.createElement("button");
    del.type = "button";
    del.className = "small danger";
    del.textContent = "删除";
    del.addEventListener("click", () => deleteToken(tk));
    actionsTd.appendChild(del);

    tr.appendChild(actionsTd);
    tbody.appendChild(tr);
  }
}

async function loadState() {
  const state = await api("/admin/api/state");
  showDashboard();
  renderState(state);
  return state;
}

function startRefresh() {
  stopRefresh();
  refreshTimer = setInterval(() => {
    if (document.hidden) return;
    loadState().catch((err) => {
      if (err.status === 401) showLogin("登录已失效，请重新登录");
    });
  }, 5000);
}

function stopRefresh() {
  if (refreshTimer) {
    clearInterval(refreshTimer);
    refreshTimer = null;
  }
}

async function login(event) {
  event.preventDefault();
  const btn = $("login-btn");
  btn.disabled = true;
  $("login-error").hidden = true;
  try {
    await api("/admin/api/login", {
      method: "POST",
      body: JSON.stringify({
        fingerprint: $("login-fingerprint").value.trim(),
        token: $("login-token").value.trim(),
      }),
    });
    $("login-token").value = "";
    await loadState();
  } catch (err) {
    $("login-error").textContent = err.message || "登录失败";
    $("login-error").hidden = false;
  } finally {
    btn.disabled = false;
  }
}

async function createToken(event) {
  event.preventDefault();
  const name = $("create-name").value.trim();
  try {
    const created = await api("/admin/api/tokens", {
      method: "POST",
      body: JSON.stringify({ name }),
    });
    $("created-token").value = created.token;
    $("created-connection").value = created.connection;
    $("create-result").hidden = false;
    $("create-name").value = "";
    toast("token 已生成");
    await loadState();
  } catch (err) {
    if (err.status === 401) showLogin("登录已失效，请重新登录");
    else toast(err.message || "生成失败", true);
  }
}

async function deleteToken(tk) {
  const label = tk.name || tk.id;
  if (!window.confirm(`删除 token「${label}」？使用它的连接会立即断开。`)) return;
  try {
    await api(`/admin/api/tokens/${encodeURIComponent(tk.id)}`, { method: "DELETE" });
    toast("已删除");
    revealed.delete(tk.id);
    await loadState();
  } catch (err) {
    if (err.status === 401) showLogin("登录已失效，请重新登录");
    else toast(err.message || "删除失败", true);
  }
}

async function logout() {
  try {
    await api("/admin/api/logout", { method: "POST" });
  } catch (_) {
    // 会话可能已过期，忽略
  }
  showLogin();
}

function setupCopyButtons() {
  document.addEventListener("click", (event) => {
    const btn = event.target.closest("[data-copy-target]");
    if (!btn) return;
    const target = $(btn.dataset.copyTarget);
    if (target) copyText(target.textContent || target.value || "");
  });
}

async function boot() {
  setupCopyButtons();
  $("login-form").addEventListener("submit", login);
  $("create-form").addEventListener("submit", createToken);
  $("logout-btn").addEventListener("click", logout);
  $("refresh-btn").addEventListener("click", () => {
    loadState()
      .then(() => toast("已刷新"))
      .catch((err) => {
        if (err.status === 401) showLogin("登录已失效，请重新登录");
        else toast(err.message || "刷新失败", true);
      });
  });

  try {
    await loadState();
  } catch (err) {
    showLogin(err.status === 401 ? "" : err.message);
  }
}

boot();
