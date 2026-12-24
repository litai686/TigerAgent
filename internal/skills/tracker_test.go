package skills

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTracker_MarkLoadedAndIsLoaded(t *testing.T) {
	t.Parallel()

	activeSkills := []*Skill{
		{Name: "go-doc"},
		{Name: "bash"},
	}
	tracker := NewTracker(activeSkills)

	require.False(t, tracker.IsLoaded("go-doc"))
	require.False(t, tracker.IsLoaded("bash"))

	tracker.MarkLoaded("go-doc")
	require.True(t, tracker.IsLoaded("go-doc"))
	require.False(t, tracker.IsLoaded("bash"))

	tracker.MarkLoaded("bash")
	require.True(t, tracker.IsLoaded("go-doc"))
	require.True(t, tracker.IsLoaded("bash"))
}

func TestTracker_NonActiveSkillCannotBeMarkedLoaded(t *testing.T) {
	t.Parallel()

	activeSkills := []*Skill{
		{Name: "go-doc"},
	}
	tracker := NewTracker(activeSkills)

	tracker.MarkLoaded("bash")
	require.False(t, tracker.IsLoaded("bash"))

	tracker.MarkLoaded("go-doc")
	require.True(t, tracker.IsLoaded("go-doc"))
}

func TestTracker_NilSafety(t *testing.T) {
	t.Parallel()

	var tracker *Tracker

	tracker.MarkLoaded("go-doc")
	require.False(t, tracker.IsLoaded("go-doc"))
}

func TestTracker_BuiltinSkillTracking(t *testing.T) {
	t.Parallel()

	// Simulate active skills including a builtin skill (tigerAgent-config).
	activeSkills := []*Skill{
		{Name: "tigerAgent-config", Description: "tigerAgent config", Builtin: true},
		{Name: "go-doc", Description: "Go docs", Builtin: false},
	}
	tracker := NewTracker(activeSkills)

	// Initially not loaded.
	require.False(t, tracker.IsLoaded("tigerAgent-config"))
	require.False(t, tracker.IsLoaded("go-doc"))

	// Mark builtin skill as loaded (simulating read via tigerAgent://...).
	tracker.MarkLoaded("tigerAgent-config")
	require.True(t, tracker.IsLoaded("tigerAgent-config"))

	// Mark user skill as loaded.
	tracker.MarkLoaded("go-doc")
	require.True(t, tracker.IsLoaded("go-doc"))
}

func TestTracker_OverriddenBuiltinNotTracked(t *testing.T) {
	t.Parallel()

	activeSkills := []*Skill{
		{Name: "bash", Description: "User bash override", Builtin: false},
	}
	tracker := NewTracker(activeSkills)

	tracker.MarkLoaded("bash")
	require.True(t, tracker.IsLoaded("bash"))

	tracker.MarkLoaded("nonexistent-builtin")
	require.False(t, tracker.IsLoaded("nonexistent-builtin"))
}
