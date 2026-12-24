package stats

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/db"
	"github.com/tigerAgent/tigerAgent/internal/projects"
	"github.com/tigerAgent/tigerAgent/internal/tokencount"
	"github.com/stretchr/testify/require"
)

var fixtureNow = time.Unix(1700002000, 0)

func part(typ string, data map[string]any) map[string]any {
	return map[string]any{"type": typ, "data": data}
}

func fixtureParts(t *testing.T, parts ...map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(parts)
	require.NoError(t, err)
	return string(raw)
}

func insertSession(t *testing.T, conn *sql.DB, id string, parent any) {
	t.Helper()
	_, err := conn.Exec(`INSERT INTO sessions (id, parent_session_id, title, updated_at, created_at) VALUES (?, ?, ?, ?, ?)`,
		id, parent, id, int64(1700000000), int64(1700000000))
	require.NoError(t, err)
}

func insertMessage(t *testing.T, conn *sql.DB, id, sessionID, role, parts string, createdAt int64, finishedAt any) {
	t.Helper()
	_, err := conn.Exec(`INSERT INTO messages (id, session_id, role, parts, created_at, updated_at, finished_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, sessionID, role, parts, createdAt, createdAt, finishedAt)
	require.NoError(t, err)
}

func createFixtureDB(t *testing.T, dataDir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	conn, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })

	insertSession(t, conn, "S1", nil)
	insertSession(t, conn, "S2", "S1$$call_1")

	insertMessage(t, conn, "m1", "S1", "user", fixtureParts(t,
		part("text", map[string]any{"text": "你好abc"}),
	), 1700000000, nil)
	insertMessage(t, conn, "m2", "S1", "assistant", fixtureParts(t,
		part("reasoning", map[string]any{"thinking": "think"}),
		part("text", map[string]any{"text": "ok"}),
		part("tool_call", map[string]any{"name": "bash", "input": `{"cmd":"ls"}`}),
	), 1700000030, int64(1700000040))
	insertMessage(t, conn, "m3", "S1", "tool", fixtureParts(t,
		part("tool_result", map[string]any{"content": "file1.txt\nabc", "data": "QUJDREVGRw=="}),
	), 1700000045, nil)
	insertMessage(t, conn, "m4", "S1", "assistant", fixtureParts(t,
		part("text", map[string]any{"text": "done"}),
	), 1700000050, int64(1700000060))
	insertMessage(t, conn, "m5", "S1", "user", fixtureParts(t,
		part("text", map[string]any{"text": "第二轮"}),
		part("binary", map[string]any{"data": "QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo="}),
	), 1700001000, nil)
	insertMessage(t, conn, "m6", "S1", "assistant", fixtureParts(t,
		part("text", map[string]any{"text": "好"}),
	), 1700001010, int64(1700001025))
	insertMessage(t, conn, "m7", "S1", "assistant", fixtureParts(t,
		part("text", map[string]any{"text": "摘要"}),
	), 1700001030, int64(1700001040))

	insertMessage(t, conn, "m8", "S2", "user", fixtureParts(t,
		part("text", map[string]any{"text": "sub prompt"}),
	), 1700000020, nil)
	insertMessage(t, conn, "m9", "S2", "assistant", fixtureParts(t,
		part("text", map[string]any{"text": "sub"}),
		part("tool_call", map[string]any{"name": "read", "input": "{}"}),
	), 1700000025, int64(1700000030))

	_, err = conn.Exec(`UPDATE messages SET is_summary_message = 1 WHERE id = 'm7'`)
	require.NoError(t, err)
	_, err = conn.Exec(`DROP TRIGGER IF EXISTS update_messages_updated_at`)
	require.NoError(t, err)
	_, err = conn.Exec(`UPDATE messages SET updated_at = 1700099999 WHERE id IN ('m1','m2','m3','m4')`)
	require.NoError(t, err)

	require.NoError(t, db.Release(dataDir))
}

func createEmptyDB(t *testing.T, dataDir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	_, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))
}

func findDaily(daily []DailyPoint, day string) *DailyPoint {
	for i := range daily {
		if daily[i].Day == day {
			return &daily[i]
		}
	}
	return nil
}

func TestOverviewFixture(t *testing.T) {
	t.Setenv("TIGERAGENT_GLOBAL_DATA", t.TempDir())
	workdir := t.TempDir()
	dataDir := filepath.Join(workdir, ".tigerAgent")
	createFixtureDB(t, dataDir)

	svc := NewService()
	out, err := svc.Overview(context.Background(), []config.DesktopWorkdir{{Path: workdir, IsDefault: true}}, Options{Now: fixtureNow})
	require.NoError(t, err)

	require.Len(t, out.Projects, 1)
	p := out.Projects[0]
	require.Equal(t, StatusOK, p.Status)
	require.Equal(t, "", p.Error)
	require.Equal(t, workdir, p.Path)
	require.Equal(t, []string{workdir}, p.Paths)
	require.Equal(t, filepath.Base(workdir), p.Name)
	require.True(t, p.IsDefault)
	require.Equal(t, dataDir, p.DataDir)
	require.EqualValues(t, 2, p.Sessions)
	require.EqualValues(t, 1, p.TopSessions)
	require.EqualValues(t, 2, p.Rounds)
	require.EqualValues(t, 5, p.Steps)
	require.EqualValues(t, 2, p.ToolCalls)
	require.EqualValues(t, 100, p.ActiveSeconds)
	require.EqualValues(t, 50, p.AvgRoundSeconds)
	require.EqualValues(t, 1700000000, p.FirstActiveAt)
	require.EqualValues(t, 1700001040, p.LastActiveAt)
	require.Equal(t, TokenBuckets{Total: 25, UserText: 9, AssistantText: 6, Reasoning: 2, ToolInput: 4, ToolResult: 4}, p.Tokens)
	require.Equal(t, []ToolCount{{Name: "bash", Count: 1}, {Name: "read", Count: 1}}, p.Tools)

	require.Equal(t, 1, out.Total.Projects)
	require.Equal(t, 1, out.Total.ProjectsWithData)
	require.Equal(t, 0, out.Total.ProjectsEmpty)
	require.Equal(t, 0, out.Total.ProjectsUnavailable)
	require.EqualValues(t, 2, out.Total.Sessions)
	require.EqualValues(t, 1, out.Total.TopSessions)
	require.EqualValues(t, 2, out.Total.Rounds)
	require.EqualValues(t, 5, out.Total.Steps)
	require.EqualValues(t, 2, out.Total.ToolCalls)
	require.EqualValues(t, 100, out.Total.ActiveSeconds)
	require.EqualValues(t, 50, out.Total.AvgRoundSeconds)
	require.EqualValues(t, 1700000000, out.Total.FirstActiveAt)
	require.EqualValues(t, 1700001040, out.Total.LastActiveAt)
	require.Equal(t, p.Tokens, out.Total.Tokens)
	require.Equal(t, p.Tools, out.ToolUsage)
	require.EqualValues(t, fixtureNow.Unix(), out.GeneratedAt)

	require.Len(t, out.Daily, dailyWindowDays)
	require.Equal(t, dayKey(fixtureNow.AddDate(0, 0, -(dailyWindowDays-1))), out.Daily[0].Day)
	require.Equal(t, dayKey(fixtureNow), out.Daily[dailyWindowDays-1].Day)
	point := findDaily(out.Daily, dayKey(time.Unix(1700000000, 0)))
	require.NotNil(t, point)
	require.Equal(t, DailyPoint{Day: point.Day, Rounds: 2, Steps: 5, ToolCalls: 2, Tokens: 25}, *point)
}

func TestOverviewMergesSharedDataDir(t *testing.T) {
	t.Setenv("TIGERAGENT_GLOBAL_DATA", t.TempDir())
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o700))
	createFixtureDB(t, filepath.Join(root, ".tigerAgent"))
	sub := filepath.Join(root, "packages", "app")
	require.NoError(t, os.MkdirAll(sub, 0o700))
	other := t.TempDir()
	createEmptyDB(t, filepath.Join(other, ".tigerAgent"))

	svc := NewService()
	out, err := svc.Overview(context.Background(), []config.DesktopWorkdir{
		{Path: sub},
		{Path: root, IsDefault: true},
		{Path: other},
	}, Options{Now: fixtureNow})
	require.NoError(t, err)

	require.Len(t, out.Projects, 2)
	merged := out.Projects[0]
	require.Equal(t, StatusOK, merged.Status)
	require.Equal(t, root, merged.Path)
	require.Equal(t, []string{sub, root}, merged.Paths)
	require.True(t, merged.IsDefault)
	require.Equal(t, filepath.Base(root), merged.Name)
	require.Equal(t, filepath.Join(root, ".tigerAgent"), merged.DataDir)
	require.EqualValues(t, 2, merged.Sessions)
	require.EqualValues(t, 2, merged.Rounds)
	require.EqualValues(t, 5, merged.Steps)
	require.EqualValues(t, 25, merged.Tokens.Total)

	empty := out.Projects[1]
	require.Equal(t, StatusEmpty, empty.Status)
	require.Equal(t, other, empty.Path)
	require.Equal(t, []string{other}, empty.Paths)
	require.False(t, empty.IsDefault)
	require.EqualValues(t, 0, empty.Sessions)
	require.Equal(t, TokenBuckets{}, empty.Tokens)
	require.Equal(t, []ToolCount{}, empty.Tools)

	require.Equal(t, 2, out.Total.Projects)
	require.Equal(t, 1, out.Total.ProjectsWithData)
	require.Equal(t, 1, out.Total.ProjectsEmpty)
	require.Equal(t, 0, out.Total.ProjectsUnavailable)
	require.EqualValues(t, 2, out.Total.Rounds)
	require.EqualValues(t, 25, out.Total.Tokens.Total)
}

func TestOverviewStatuses(t *testing.T) {
	t.Setenv("TIGERAGENT_GLOBAL_DATA", t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(config.GlobalConfigData()), "projects.json"), []byte("{bad json"), 0o600))

	root := t.TempDir()
	missing := filepath.Join(root, "missing")
	fileAsDir := filepath.Join(root, "file")
	require.NoError(t, os.WriteFile(fileAsDir, []byte("x"), 0o600))
	noData := filepath.Join(root, "no-data")
	require.NoError(t, os.MkdirAll(noData, 0o700))
	emptyDir := filepath.Join(root, "empty")
	createEmptyDB(t, filepath.Join(emptyDir, ".tigerAgent"))
	broken := filepath.Join(root, "broken")
	require.NoError(t, os.MkdirAll(filepath.Join(broken, ".tigerAgent"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(broken, ".tigerAgent", "tigerAgent.db"), []byte("not a sqlite database"), 0o600))

	svc := NewService()
	out, err := svc.Overview(context.Background(), []config.DesktopWorkdir{
		{Path: missing, IsDefault: true},
		{Path: fileAsDir},
		{Path: noData},
		{Path: emptyDir},
		{Path: broken},
	}, Options{Now: fixtureNow})
	require.NoError(t, err)
	require.Len(t, out.Projects, 5)

	for _, idx := range []int{0, 1, 2, 3, 4} {
		p := out.Projects[idx]
		require.Equal(t, TokenBuckets{}, p.Tokens)
		require.Equal(t, []ToolCount{}, p.Tools)
		require.EqualValues(t, 0, p.Rounds)
		require.EqualValues(t, 0, p.Sessions)
		require.EqualValues(t, 0, p.ToolCalls)
		require.EqualValues(t, 0, p.ActiveSeconds)
		require.Equal(t, []string{p.Path}, p.Paths)
		require.Equal(t, idx == 0, p.IsDefault)
	}
	for _, idx := range []int{0, 1, 2, 3} {
		require.Equal(t, "", out.Projects[idx].Error)
	}

	require.Equal(t, StatusMissing, out.Projects[0].Status)
	require.Equal(t, missing, out.Projects[0].Path)
	require.Equal(t, StatusMissing, out.Projects[1].Status)
	require.Equal(t, fileAsDir, out.Projects[1].Path)
	require.Equal(t, StatusNoData, out.Projects[2].Status)
	require.Equal(t, noData, out.Projects[2].Path)
	require.Equal(t, StatusEmpty, out.Projects[3].Status)
	require.Equal(t, emptyDir, out.Projects[3].Path)
	require.Equal(t, StatusError, out.Projects[4].Status)
	require.Equal(t, broken, out.Projects[4].Path)
	require.NotEmpty(t, out.Projects[4].Error)
	require.Equal(t, "", out.Projects[3].Error)

	require.Equal(t, 5, out.Total.Projects)
	require.Equal(t, 0, out.Total.ProjectsWithData)
	require.Equal(t, 1, out.Total.ProjectsEmpty)
	require.Equal(t, 4, out.Total.ProjectsUnavailable)
	require.EqualValues(t, 0, out.Total.Rounds)
	require.Equal(t, TokenBuckets{}, out.Total.Tokens)
	require.Equal(t, []ToolCount{}, out.ToolUsage)
	require.Len(t, out.Daily, dailyWindowDays)
}

func TestOverviewSkipsInvalidPartsJSON(t *testing.T) {
	t.Setenv("TIGERAGENT_GLOBAL_DATA", t.TempDir())
	workdir := t.TempDir()
	dataDir := filepath.Join(workdir, ".tigerAgent")
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	conn, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })
	insertSession(t, conn, "S1", nil)
	insertMessage(t, conn, "m1", "S1", "user", fixtureParts(t, part("text", map[string]any{"text": "hi"})), 1700000000, nil)
	insertMessage(t, conn, "m2", "S1", "assistant", "not-json", 1700000010, int64(1700000020))
	require.NoError(t, db.Release(dataDir))

	svc := NewService()
	out, err := svc.Overview(context.Background(), []config.DesktopWorkdir{{Path: workdir, IsDefault: true}}, Options{Now: fixtureNow})
	require.NoError(t, err)
	p := out.Projects[0]
	require.Equal(t, StatusOK, p.Status)
	require.EqualValues(t, 1, p.Sessions)
	require.EqualValues(t, 1, p.Rounds)
	require.EqualValues(t, 1, p.Steps)
	require.EqualValues(t, 0, p.ToolCalls)
	require.EqualValues(t, 1, p.Tokens.Total)
	require.Equal(t, []ToolCount{}, p.Tools)
}

func TestOverviewResolvesRegisteredDataDir(t *testing.T) {
	globalData := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_DATA", globalData)
	workdir := t.TempDir()
	customDataDir := filepath.Join(t.TempDir(), "custom-data")
	createFixtureDB(t, customDataDir)
	list := projects.ProjectList{Projects: []projects.Project{{
		Path:         workdir,
		DataDir:      customDataDir,
		LastAccessed: time.Unix(1700000000, 0),
	}}}
	require.NoError(t, projects.Save(&list))

	svc := NewService()
	out, err := svc.Overview(context.Background(), []config.DesktopWorkdir{{Path: workdir, IsDefault: true}}, Options{Now: fixtureNow})
	require.NoError(t, err)
	require.Len(t, out.Projects, 1)
	p := out.Projects[0]
	require.Equal(t, StatusOK, p.Status)
	require.Equal(t, filepath.Clean(customDataDir), p.DataDir)
	require.EqualValues(t, 2, p.Rounds)
	require.EqualValues(t, 25, p.Tokens.Total)
}

func TestOverviewCacheAndForce(t *testing.T) {
	t.Setenv("TIGERAGENT_GLOBAL_DATA", t.TempDir())
	workdir := t.TempDir()
	dataDir := filepath.Join(workdir, ".tigerAgent")
	createFixtureDB(t, dataDir)
	workdirs := []config.DesktopWorkdir{{Path: workdir, IsDefault: true}}
	ctx := context.Background()
	svc := NewService()

	first, err := svc.Overview(ctx, workdirs, Options{Now: fixtureNow})
	require.NoError(t, err)
	require.EqualValues(t, 2, first.Projects[0].Rounds)

	dbPath := filepath.Join(dataDir, "tigerAgent.db")
	stamp, err := fileStampOf(dbPath)
	require.NoError(t, err)
	key := normalizeDir(dataDir)
	sentinel := scanResult{tools: []ToolCount{}, daily: map[string]dayAccum{}, sessions: 1, rounds: 999}

	svc.mu.Lock()
	svc.cache[key] = cacheEntry{stamp: stamp, result: sentinel}
	svc.mu.Unlock()

	hit, err := svc.Overview(ctx, workdirs, Options{Now: fixtureNow})
	require.NoError(t, err)
	require.EqualValues(t, 999, hit.Projects[0].Rounds)

	forced, err := svc.Overview(ctx, workdirs, Options{Now: fixtureNow, Force: true})
	require.NoError(t, err)
	require.EqualValues(t, 2, forced.Projects[0].Rounds)

	refreshed, err := svc.Overview(ctx, workdirs, Options{Now: fixtureNow})
	require.NoError(t, err)
	require.EqualValues(t, 2, refreshed.Projects[0].Rounds)

	staleStamp := stamp
	staleStamp.mainSize++
	svc.mu.Lock()
	svc.cache[key] = cacheEntry{stamp: staleStamp, result: sentinel}
	svc.mu.Unlock()

	rescanned, err := svc.Overview(ctx, workdirs, Options{Now: fixtureNow})
	require.NoError(t, err)
	require.EqualValues(t, 2, rescanned.Projects[0].Rounds)

	nextDay, err := svc.Overview(ctx, workdirs, Options{Now: fixtureNow.AddDate(0, 0, 1)})
	require.NoError(t, err)
	require.Len(t, nextDay.Daily, dailyWindowDays)
	require.Equal(t, dayKey(fixtureNow.AddDate(0, 0, 1)), nextDay.Daily[dailyWindowDays-1].Day)
	require.EqualValues(t, 0, nextDay.Daily[dailyWindowDays-1].Tokens)
	point := findDaily(nextDay.Daily, dayKey(time.Unix(1700000000, 0)))
	require.NotNil(t, point)
	require.EqualValues(t, 25, point.Tokens)
	require.EqualValues(t, 2, nextDay.Projects[0].Rounds)
}

func TestBuildDailyWindow(t *testing.T) {
	base := time.Date(2026, 12, 20, 17, 42, 10, 0, time.Local)
	days := map[string]dayAccum{
		"2026-12-20": {rounds: 3, steps: 7, toolCalls: 2, tokens: 100},
		"2026-11-21": {rounds: 1, steps: 2, toolCalls: 3, tokens: 40},
		"2026-11-20": {rounds: 9, steps: 9, toolCalls: 9, tokens: 9},
		"2026-12-21": {rounds: 9, steps: 9, toolCalls: 9, tokens: 9},
	}
	out := buildDaily(days, base)
	require.Len(t, out, dailyWindowDays)
	require.Equal(t, "2026-11-21", out[0].Day)
	require.Equal(t, "2026-12-20", out[dailyWindowDays-1].Day)
	require.Equal(t, DailyPoint{Day: "2026-11-21", Rounds: 1, Steps: 2, ToolCalls: 3, Tokens: 40}, out[0])
	require.Equal(t, DailyPoint{Day: "2026-12-20", Rounds: 3, Steps: 7, ToolCalls: 2, Tokens: 100}, out[dailyWindowDays-1])
	var rounds int64
	for _, p := range out {
		rounds += p.Rounds
	}
	require.EqualValues(t, 4, rounds)

	rolled := buildDaily(days, base.AddDate(0, 0, 1))
	require.Len(t, rolled, dailyWindowDays)
	require.Equal(t, "2026-11-22", rolled[0].Day)
	require.Equal(t, "2026-12-21", rolled[dailyWindowDays-1].Day)
	require.Equal(t, DailyPoint{Day: "2026-12-21", Rounds: 9, Steps: 9, ToolCalls: 9, Tokens: 9}, rolled[dailyWindowDays-1])
	require.Nil(t, findDaily(rolled, "2026-11-21"))
}

func TestTokenCountFormula(t *testing.T) {
	samples := []string{"", "a", "abc", "abcd", "abcde", "你好", "你好abc", "第二轮", "think", `{"cmd":"ls"}`, "file1.txt\nabc", "摘要", "sub prompt", "😀"}
	for _, s := range samples {
		require.Equal(t, tokencount.Count(s), tokenCount(s), "sample %q", s)
	}
	require.Equal(t, int64(0), tokenCount(""))
	require.Equal(t, int64(3), tokenCount("éééé"))
	require.Equal(t, int64(3), tokenCount("😀😀"))
}

func TestParseMessageParts(t *testing.T) {
	parts := fixtureParts(t,
		part("text", map[string]any{"text": "你好abc"}),
		part("reasoning", map[string]any{"thinking": "think"}),
		part("tool_call", map[string]any{"name": "bash", "input": `{"cmd":"ls"}`}),
		part("tool_call", map[string]any{"input": "{}"}),
		part("tool_result", map[string]any{"content": "file1.txt\nabc"}),
		part("binary", map[string]any{"data": "QUJDREVGRw=="}),
	)
	st := parseMessageParts("assistant", parts)
	require.Equal(t, "assistant", st.role)
	require.EqualValues(t, 2, st.toolCalls)
	require.Equal(t, TokenBuckets{AssistantText: 3, Reasoning: 2, ToolInput: 4, ToolResult: 4}, st.tokens)
	require.ElementsMatch(t, []ToolCount{{Name: "bash", Count: 1}, {Name: "unknown", Count: 1}}, st.tools)

	user := parseMessageParts("user", parts)
	require.Equal(t, TokenBuckets{UserText: 3, Reasoning: 2, ToolInput: 4, ToolResult: 4}, user.tokens)

	invalid := parseMessageParts("assistant", "not-json")
	require.EqualValues(t, 0, invalid.toolCalls)
	require.Equal(t, TokenBuckets{}, invalid.tokens)
	require.Empty(t, invalid.tools)

	edge := parseMessageParts("assistant", `[{"type":"text","data":{"text":null}},{"type":"text"},{"type":"text","data":{"text":123}},{"type":"reasoning","data":"bad"},{"type":"tool_call","data":{"name":"","input":""}}]`)
	require.EqualValues(t, 1, edge.toolCalls)
	require.Equal(t, TokenBuckets{AssistantText: 1}, edge.tokens)
	require.Equal(t, []ToolCount{{Name: "", Count: 1}}, edge.tools)
}

func TestOverviewIncrementalCache(t *testing.T) {
	t.Setenv("TIGERAGENT_GLOBAL_DATA", t.TempDir())
	workdir := t.TempDir()
	dataDir := filepath.Join(workdir, ".tigerAgent")
	createFixtureDB(t, dataDir)
	workdirs := []config.DesktopWorkdir{{Path: workdir, IsDefault: true}}
	svc := NewService()
	ctx := context.Background()

	first, err := svc.Overview(ctx, workdirs, Options{Now: fixtureNow})
	require.NoError(t, err)
	require.EqualValues(t, 2, first.Projects[0].Rounds)
	require.EqualValues(t, 25, first.Projects[0].Tokens.Total)

	key := normalizeDir(dataDir)
	svc.mu.Lock()
	entry := svc.cache[key]
	svc.mu.Unlock()
	require.Len(t, entry.msgs, 9)
	m1 := entry.msgs["m1"]
	m2 := entry.msgs["m2"]
	require.NotNil(t, m1)
	require.NotNil(t, m2)

	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })
	_, err = conn.Exec(`INSERT INTO messages (id, session_id, role, parts, created_at, updated_at, finished_at) VALUES ('m10', 'S1', 'user', ?, 1700002000, 1700002000, NULL)`, fixtureParts(t, part("text", map[string]any{"text": "new"})))
	require.NoError(t, err)
	_, err = conn.Exec(`UPDATE messages SET parts = ?, finished_at = 1700000060, updated_at = 1700105000 WHERE id = 'm1'`, fixtureParts(t, part("text", map[string]any{"text": "x"})))
	require.NoError(t, err)
	_, err = conn.Exec(`DELETE FROM messages WHERE id = 'm4'`)
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	second, err := svc.Overview(ctx, workdirs, Options{Now: fixtureNow})
	require.NoError(t, err)
	p := second.Projects[0]
	require.Equal(t, StatusOK, p.Status)
	require.EqualValues(t, 2, p.Sessions)
	require.EqualValues(t, 3, p.Rounds)
	require.EqualValues(t, 4, p.Steps)
	require.EqualValues(t, 85, p.ActiveSeconds)
	require.EqualValues(t, 1700002000, p.LastActiveAt)
	require.Equal(t, TokenBuckets{Total: 23, UserText: 8, AssistantText: 5, Reasoning: 2, ToolInput: 4, ToolResult: 4}, p.Tokens)
	require.Equal(t, []ToolCount{{Name: "bash", Count: 1}, {Name: "read", Count: 1}}, p.Tools)

	svc.mu.Lock()
	next := svc.cache[key]
	svc.mu.Unlock()
	require.Len(t, next.msgs, 9)
	require.Same(t, m2, next.msgs["m2"])
	require.NotSame(t, m1, next.msgs["m1"])
	require.NotContains(t, next.msgs, "m4")
	require.Contains(t, next.msgs, "m10")
}

func TestOverviewIncrementalReparsesRecentMessage(t *testing.T) {
	t.Setenv("TIGERAGENT_GLOBAL_DATA", t.TempDir())
	workdir := t.TempDir()
	dataDir := filepath.Join(workdir, ".tigerAgent")
	createFixtureDB(t, dataDir)
	workdirs := []config.DesktopWorkdir{{Path: workdir, IsDefault: true}}
	svc := NewService()
	ctx := context.Background()

	first, err := svc.Overview(ctx, workdirs, Options{Now: fixtureNow})
	require.NoError(t, err)
	require.EqualValues(t, 25, first.Projects[0].Tokens.Total)

	key := normalizeDir(dataDir)
	svc.mu.Lock()
	entry := svc.cache[key]
	entry.scannedAt = 1700100000
	svc.cache[key] = entry
	svc.mu.Unlock()

	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })
	_, err = conn.Exec(`UPDATE messages SET parts = ?, updated_at = 1700099999 WHERE id = 'm1'`, fixtureParts(t, part("text", map[string]any{"text": "abcdefgh"})))
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	second, err := svc.Overview(ctx, workdirs, Options{Now: fixtureNow})
	require.NoError(t, err)
	require.Equal(t, TokenBuckets{Total: 24, UserText: 8, AssistantText: 6, Reasoning: 2, ToolInput: 4, ToolResult: 4}, second.Projects[0].Tokens)
}

func TestOverviewConcurrent(t *testing.T) {
	t.Setenv("TIGERAGENT_GLOBAL_DATA", t.TempDir())
	root := t.TempDir()
	createFixtureDB(t, filepath.Join(root, ".tigerAgent"))
	other := t.TempDir()
	createEmptyDB(t, filepath.Join(other, ".tigerAgent"))
	workdirs := []config.DesktopWorkdir{{Path: root, IsDefault: true}, {Path: other}}
	svc := NewService()

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out, err := svc.Overview(context.Background(), workdirs, Options{Now: fixtureNow, Force: i%2 == 1})
			if err != nil {
				errs <- err
				return
			}
			if len(out.Projects) != 2 || out.Total.Rounds != 2 || out.Total.Tokens.Total != 25 {
				errs <- fmt.Errorf("unexpected overview total: %+v", out.Total)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}
