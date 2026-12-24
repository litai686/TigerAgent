import { getSession } from "./session.js";

const handlers = new Map();
const streams = new Map();
const failures = new Map();

export function listen(event, handler) {
  if (typeof handler !== "function") return Promise.resolve(function () {});
  let set = handlers.get(event);
  if (!set) {
    set = new Set();
    handlers.set(event, set);
  }
  set.add(handler);
  return Promise.resolve(function () {
    const current = handlers.get(event);
    if (current) current.delete(handler);
  });
}

export function emit(event, payload) {
  const set = handlers.get(event);
  if (!set) return;
  Array.from(set).forEach(function (fn) {
    try {
      fn({ payload });
    } catch (e) {
      console.error("[web-ipc] event handler failed:", event, e);
    }
  });
}

function isSubAgent(data) {
  var sid = data && data.payload && data.payload.payload && data.payload.payload.session_id;
  return typeof sid === "string" && sid.indexOf("$$") !== -1;
}

export function closeWorkspace(workspaceId) {
  const es = streams.get(workspaceId);
  if (es) {
    try { es.close(); } catch (_) {}
    streams.delete(workspaceId);
  }
  failures.delete(workspaceId);
}

export function closeAll() {
  Array.from(streams.keys()).forEach(closeWorkspace);
}

export function subscribeWorkspace(workspaceId, clientId, onUnauthorized) {
  closeWorkspace(workspaceId);
  const url = "/v1/workspaces/" + encodeURIComponent(workspaceId) +
    "/events?client_id=" + encodeURIComponent(clientId);
  const es = new EventSource(url, { withCredentials: true });
  streams.set(workspaceId, es);
  let readyResolve;
  const ready = new Promise(function (resolve) {
    readyResolve = resolve;
  });
  const markReady = function () {
    if (readyResolve) {
      const fn = readyResolve;
      readyResolve = null;
      fn();
    }
  };
  const readyTimer = setTimeout(markReady, 1500);

  es.onopen = function () {
    clearTimeout(readyTimer);
    markReady();
  };

  es.onmessage = function (event) {
    failures.set(workspaceId, 0);
    let data;
    try { data = JSON.parse(event.data); } catch (_) { return; }
    if (isSubAgent(data)) return;
    emit("agent-sse-event", {
      type: data && data.type ? data.type : "",
      data: data,
      workspace_id: workspaceId,
    });
  };

  es.onerror = async function () {
    if (streams.get(workspaceId) !== es) return;
    let session = null;
    let sessionError = null;
    try { session = await getSession(); } catch (e) { sessionError = e; }
    if (session === null && !sessionError) {
      closeWorkspace(workspaceId);
      if (onUnauthorized) onUnauthorized();
      return;
    }
    const n = (failures.get(workspaceId) || 0) + 1;
    failures.set(workspaceId, n);
    emit("agent-sse-error", { workspace_id: workspaceId });
    if (n === 5) { emit("agent-connection-lost", { workspace_id: workspaceId }); emit("agent-server-died", { workspace_id: workspaceId }); }
  };

  return ready;
}
