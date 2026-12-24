package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/db"
	"github.com/tigerAgent/tigerAgent/internal/stats"
)

func createStatsFixture(t *testing.T, workdir string) {
	t.Helper()
	dataDir := filepath.Join(workdir, ".tigerAgent")
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	conn, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })

	_, err = conn.Exec(`INSERT INTO sessions (id, parent_session_id, title, updated_at, created_at) VALUES ('S1', NULL, 's1', 1700000000, 1700000000)`)
	require.NoError(t, err)
	_, err = conn.Exec(`INSERT INTO messages (id, session_id, role, parts, created_at, updated_at, finished_at) VALUES
		('m1', 'S1', 'user', '[{"type":"text","data":{"text":"hi"}}]', 1700000000, 1700000000, NULL),
		('m2', 'S1', 'assistant', '[{"type":"text","data":{"text":"ok"}}]', 1700000010, 1700000010, 1700000020)`)
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))
}

func TestStatsOverviewHandler(t *testing.T) {
	workdir := t.TempDir()
	createStatsFixture(t, workdir)
	initial := fmt.Sprintf(`{"desktop":{"workdirs":[{"path":%q,"is_default":true}]}}`, workdir)
	h := newSettingsHarness(t, initial)
	require.NotNil(t, h.srv.statsSvc)
	h.srv.PrewarmStats(context.Background())

	rec := h.request(t, http.MethodGet, "/v1/stats/overview", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	require.Contains(t, raw, "generated_at")
	require.Contains(t, raw, "total")
	require.Contains(t, raw, "projects")
	require.Contains(t, raw, "tool_usage")
	require.Contains(t, raw, "daily")

	var out stats.StatsOverview
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Greater(t, out.GeneratedAt, int64(0))
	require.Equal(t, 1, out.Total.Projects)
	require.Equal(t, 1, out.Total.ProjectsWithData)
	require.Equal(t, 0, out.Total.ProjectsEmpty)
	require.Equal(t, 0, out.Total.ProjectsUnavailable)
	require.EqualValues(t, 1, out.Total.Sessions)
	require.EqualValues(t, 1, out.Total.TopSessions)
	require.EqualValues(t, 1, out.Total.Rounds)
	require.EqualValues(t, 1, out.Total.Steps)
	require.EqualValues(t, 20, out.Total.ActiveSeconds)
	require.EqualValues(t, 20, out.Total.AvgRoundSeconds)
	require.EqualValues(t, 1700000000, out.Total.FirstActiveAt)
	require.EqualValues(t, 1700000020, out.Total.LastActiveAt)
	require.Equal(t, int64(2), out.Total.Tokens.Total)
	require.Equal(t, int64(1), out.Total.Tokens.UserText)
	require.Equal(t, int64(1), out.Total.Tokens.AssistantText)
	require.Len(t, out.Projects, 1)
	p := out.Projects[0]
	require.Equal(t, "ok", p.Status)
	require.Equal(t, workdir, p.Path)
	require.Equal(t, []string{workdir}, p.Paths)
	require.True(t, p.IsDefault)
	require.Equal(t, filepath.Join(workdir, ".tigerAgent"), p.DataDir)
	require.Empty(t, p.Error)
	require.EqualValues(t, 1, p.Rounds)
	require.Equal(t, []stats.ToolCount{}, p.Tools)
	require.Len(t, out.Daily, 30)

	rec = h.request(t, http.MethodGet, "/v1/stats/overview?force=1", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var forced stats.StatsOverview
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &forced))
	require.EqualValues(t, 1, forced.Total.Rounds)
	require.Equal(t, workdir, forced.Projects[0].Path)

	rec = h.request(t, http.MethodGet, "/v1/stats/overview?force=true", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	second := t.TempDir()
	rec = h.request(t, http.MethodPost, "/v1/settings/workdirs", fmt.Sprintf(`{"path":%q}`, second))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = h.request(t, http.MethodGet, "/v1/settings/workdirs", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var workdirs struct {
		Workdirs []struct {
			Path      string `json:"path"`
			IsDefault bool   `json:"is_default"`
		} `json:"workdirs"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &workdirs))

	rec = h.request(t, http.MethodGet, "/v1/stats/overview", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var updated stats.StatsOverview
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	require.Equal(t, 2, updated.Total.Projects)
	require.Equal(t, 1, updated.Total.ProjectsWithData)
	require.Equal(t, 0, updated.Total.ProjectsEmpty)
	require.Equal(t, 1, updated.Total.ProjectsUnavailable)
	require.EqualValues(t, 1, updated.Total.Rounds)
	require.Len(t, updated.Projects, 2)
	require.Equal(t, workdir, updated.Projects[0].Path)
	require.Equal(t, second, updated.Projects[1].Path)
	require.Equal(t, "no_data", updated.Projects[1].Status)
	require.Len(t, workdirs.Workdirs, 2)
	require.Equal(t, workdirs.Workdirs[0].Path, updated.Projects[0].Path)
	require.Equal(t, workdirs.Workdirs[0].IsDefault, updated.Projects[0].IsDefault)
	require.Equal(t, workdirs.Workdirs[1].Path, updated.Projects[1].Path)
	require.Equal(t, workdirs.Workdirs[1].IsDefault, updated.Projects[1].IsDefault)

	h.srv.network = "tcp"
	req := httptest.NewRequest(http.MethodGet, "/v1/stats/overview", strings.NewReader(""))
	req.RemoteAddr = "10.1.2.3:12345"
	rec = httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), "[config:local_only]")

	req = httptest.NewRequest(http.MethodGet, "/v1/stats/overview", strings.NewReader(""))
	req.RemoteAddr = "127.0.0.1:12345"
	rec = httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
