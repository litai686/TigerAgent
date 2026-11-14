package backend

import (
	"errors"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/agent"
	railctx "github.com/tigerAgent/tigerAgent/internal/context"
)

// 项目记忆（跨会话约束/决策）必须由服务端读写：project_memory.json 与服务端
// 内存里的 ProjectStore 是同一份数据，桌面端直接按 data_dir 拼路径去写，在
// 服务端不是本机时只会写到一个不存在的目录。这里通过 coordinator 暴露的
// ProjectMemoryStore 读写，保证内存副本与磁盘同步。

// GetProjectMemory returns the cross-session anchors of the workspace.
func (b *Backend) GetProjectMemory(workspaceID string) ([]railctx.Anchor, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}
	store, err := wsProjectMemory(ws)
	if err != nil {
		return nil, err
	}
	return store.ProjectMemory(), nil
}

// SetProjectMemory replaces the cross-session anchors. The desktop editor sends
// the whole edited list, so unknown kinds/empty values are dropped here instead
// of trusting the client.
func (b *Backend) SetProjectMemory(workspaceID string, anchors []railctx.Anchor) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}
	store, err := wsProjectMemory(ws)
	if err != nil {
		return err
	}
	return store.SetProjectMemory(normalizeProjectAnchors(anchors))
}

// wsProjectMemory resolves the project-memory capability of a workspace.
// Agent startup is lazy, so an uninitialized workspace reports a clear error
// rather than silently dropping the edit.
func wsProjectMemory(ws *Workspace) (agent.ProjectMemoryStore, error) {
	if ws.App == nil || ws.AgentCoordinator == nil {
		return nil, errors.New("agent 未初始化：请先创建会话或初始化 Agent 后再编辑项目记忆")
	}
	store, ok := ws.AgentCoordinator.(agent.ProjectMemoryStore)
	if !ok {
		return nil, errors.New("当前 Agent 实现不支持项目记忆")
	}
	return store, nil
}

// normalizeProjectAnchors applies the same cleanup the desktop used to do
// locally: keep constraint/decision only, drop empty values, trim text and
// stamp updated_at so the UI can sort/show freshness.
func normalizeProjectAnchors(anchors []railctx.Anchor) []railctx.Anchor {
	now := time.Now().Unix()
	out := make([]railctx.Anchor, 0, len(anchors))
	for _, a := range anchors {
		if a.Kind != railctx.KindConstraint && a.Kind != railctx.KindDecision {
			continue
		}
		value := strings.TrimSpace(a.Value)
		if value == "" {
			continue
		}
		a.Value = value
		a.Key = strings.TrimSpace(a.Key)
		a.Why = strings.TrimSpace(a.Why)
		if a.UpdatedAt == 0 {
			a.UpdatedAt = now
		}
		out = append(out, a)
	}
	return out
}
