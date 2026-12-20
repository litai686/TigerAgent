// Agent 权限模式同步：审批模式已移除，服务端固定 YOLO 直通（不产生权限请求），
// 无需再向服务端同步 skip 状态。
import { S } from "./store.js";
import { api } from "./api.js";

// 切换/新建会话、切换工作区时的清理钩子。
// 弹窗与排队逻辑已删除，保留空实现以兼容各调用点（session/sse/workspace）。
export function resetPermissionState() {}

// 服务端固定 YOLO，不再需要把权限模式同步到 /permissions/skip（接口已删除）。
export async function syncModeToServer() {}

// 旧服务端兼容：正常固定 YOLO 服务端不会发送 permission_request，
// 若收到则直接授予，避免阻塞到工具超时。
export function handlePermissionRequest(data) {
  api("POST", "/v1/workspaces/" + S.serverInfo.workspace_id + "/permissions/grant", {
    permission: data, action: "allow"
  }).catch(function(e) { console.warn("[agent] 权限自动放行失败:", e); });
}
