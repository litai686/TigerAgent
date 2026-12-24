const invoke = window.__agent_invoke;

function maskBody(body) {
  if (!body || typeof body !== "object") return body;
  var masked = {};
  for (var k in body) {
    if (/api_key|apikey|secret|password|token/i.test(k) && typeof body[k] === "string") {
      masked[k] = "***";
    } else {
      masked[k] = body[k];
    }
  }
  return masked;
}

export { invoke };

export async function api(method, path, body) {
  if (typeof window.__agent_invoke !== "function") {
    throw new Error("桌面桥不可用，无法访问 Agent 服务");
  }
  console.log("[agent] API:", method, path, body ? JSON.stringify(maskBody(body)).substring(0, 100) : "");
  try {
    return await window.__agent_invoke("agent_http_request", { method, path, body: body || null });
  } catch (e) {
    console.error("[agent] API 失败:", method, path, "→", e);
    throw e;
  }
}
