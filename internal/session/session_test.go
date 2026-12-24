package session

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/db"
)

func TestEstimatedUsageStateSurvivesFetchModifySave(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)
	created.PromptTokens = 100
	created.CompletionTokens = 50
	created.EstimatedUsage = true

	saved, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)
	require.True(t, saved.EstimatedUsage)

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.True(t, fetched.EstimatedUsage)

	fetched.Todos = []Todo{{
		Content:    "Check estimate state",
		Status:     TodoStatusInProgress,
		ActiveForm: "Checking estimate state",
	}}

	updated, err := sessions.Save(t.Context(), fetched)
	require.NoError(t, err)
	require.True(t, updated.EstimatedUsage)

	refetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.True(t, refetched.EstimatedUsage)
}

func TestEstimatedUsageStateCanBeClearedByExplicitSave(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)
	created.PromptTokens = 100
	created.CompletionTokens = 50
	created.EstimatedUsage = true

	saved, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)
	require.True(t, saved.EstimatedUsage)

	saved.EstimatedUsage = false
	updated, err := sessions.Save(t.Context(), saved)
	require.NoError(t, err)
	require.False(t, updated.EstimatedUsage)

	refetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.False(t, refetched.EstimatedUsage)
}

func TestCountIncompleteTodos(t *testing.T) {
	t.Parallel()
	require.Equal(t, 0, CountIncompleteTodos(nil))
	require.Equal(t, 3, CountIncompleteTodos([]Todo{
		{Content: "A", Status: TodoStatusPending},
		{Content: "B", Status: TodoStatusInProgress},
		{Content: "C", Status: TodoStatusCompleted},
		{Content: "D", Status: TodoStatusPending},
	}))
	require.Equal(t, 0, CountIncompleteTodos([]Todo{
		{Content: "A", Status: TodoStatusCompleted},
	}))
}

func TestTodosProgressEqual(t *testing.T) {
	t.Parallel()
	before := []Todo{
		{Content: "A", Status: TodoStatusCompleted},
		{Content: "B", Status: TodoStatusInProgress},
	}
	reordered := []Todo{
		{Content: "B", Status: TodoStatusInProgress, ActiveForm: "Doing B"},
		{Content: "A", Status: TodoStatusCompleted, ActiveForm: "Doing A"},
	}
	require.True(t, TodosProgressEqual(before, reordered))
	require.Equal(t, TodosProgressSignature(before), TodosProgressSignature(reordered))
	require.Empty(t, TodosProgressSignature(nil))

	changed := []Todo{
		{Content: "A", Status: TodoStatusCompleted},
		{Content: "B", Status: TodoStatusCompleted},
		{Content: "C", Status: TodoStatusPending},
	}
	require.False(t, TodosProgressEqual(before, changed))
	require.NotEqual(t, TodosProgressSignature(before), TodosProgressSignature(changed))
}
