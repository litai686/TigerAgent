package context

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStateStorePutGetResolve(t *testing.T) {
	s := NewStateStore()
	ref := s.Put("cred", "sk-1234567890secret")
	require.True(t, strings.HasPrefix(ref, "ext://"))

	payload, ok := s.Get(ref)
	require.True(t, ok)
	require.Equal(t, "sk-1234567890secret", payload)

	// Without the prefix also resolves.
	payload, ok = s.Get(strings.TrimPrefix(ref, "ext://"))
	require.True(t, ok)
	require.Equal(t, "sk-1234567890secret", payload)

	text := "call the api with " + ref + " and continue"
	resolved := s.Resolve(text)
	require.Equal(t, "call the api with sk-1234567890secret and continue", resolved)

	// Unknown references are left untouched.
	require.Equal(t, "ext://nope-9", s.Resolve("ext://nope-9"))
}
