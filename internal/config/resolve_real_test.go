package config

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/env"
)

// These tests exercise the full shell-expansion path (no mocks,
// no injected Expander) to catch regressions that only surface when
// internal/shell actually runs the value. Table-level unit tests with
// fake expanders live in resolve_test.go.

// realShellResolver builds a resolver backed by a shell env that
// contains PATH + the caller-supplied overrides. Production callers
// get PATH for free via env.New(); these tests need it so $(cat ...)
// and similar inner commands can resolve.
func realShellResolver(vars map[string]string) VariableResolver {
	m := map[string]string{"PATH": os.Getenv("PATH")}
	maps.Copy(m, vars)
	return NewShellVariableResolver(env.NewFromMap(m))
}

func writeTempFile(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "secret")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func TestResolvedEnv_RealShell_Success(t *testing.T) {
	t.Parallel()

	withNL := filepath.ToSlash(writeTempFile(t, "token-with-nl\n"))
	noNL := filepath.ToSlash(writeTempFile(t, "token-no-nl"))

	m := MCPConfig{
		Env: map[string]string{
			"TOK_NL": fmt.Sprintf("$(cat %s)", withNL),
			"TOK_NO": fmt.Sprintf("$(cat %s)", noNL),

			"FALLBACK": "${MCP_MISSING:-fallback}",

			"PADDED": "  $(echo v)  ",

			"PAREN": `$(echo ")")`,

			"SPACEY": `$(echo "a b")`,

			"GLOB": "*.go",
		},
	}

	got, err := m.ResolvedEnv(realShellResolver(nil))
	require.NoError(t, err)

	want := []string{
		"FALLBACK=fallback",
		"GLOB=*.go",
		"PADDED=  v  ",
		"PAREN=)",
		"SPACEY=a b",
		"TOK_NL=token-with-nl",
		"TOK_NO=token-no-nl",
	}
	require.Equal(t, want, got)
}

func TestResolvedEnv_RealShell_DoesNotMutate(t *testing.T) {
	t.Parallel()

	t.Run("success path leaves Env untouched", func(t *testing.T) {
		t.Parallel()
		m := MCPConfig{Env: map[string]string{"TOKEN": "$(echo shh)"}}
		orig := maps.Clone(m.Env)

		_, err := m.ResolvedEnv(realShellResolver(nil))
		require.NoError(t, err)
		require.Equal(t, orig, m.Env)
	})

	t.Run("failure path leaves Env untouched", func(t *testing.T) {
		t.Parallel()
		m := MCPConfig{Env: map[string]string{"BROKEN": "$(false)"}}
		orig := maps.Clone(m.Env)

		_, err := m.ResolvedEnv(realShellResolver(nil))
		require.Error(t, err)
		require.Equal(t, orig, m.Env, "map must be preserved on error")
	})
}

func TestResolvedEnv_RealShell_Idempotent(t *testing.T) {
	t.Parallel()

	m := MCPConfig{
		Env: map[string]string{
			"A": "$(echo one)",
			"B": "$(echo two)",
			"C": "literal",
		},
	}
	r := realShellResolver(nil)

	first, err := m.ResolvedEnv(r)
	require.NoError(t, err)
	second, err := m.ResolvedEnv(r)
	require.NoError(t, err)
	require.Equal(t, first, second)
}

func TestResolvedEnv_RealShell_Deterministic(t *testing.T) {
	t.Parallel()

	m := MCPConfig{Env: map[string]string{
		"Z": "z",
		"A": "a",
		"M": "m",
	}}

	got, err := m.ResolvedEnv(realShellResolver(nil))
	require.NoError(t, err)
	require.True(t, slices.IsSorted(got), "env slice must be sorted; got %v", got)
}

func TestResolvedEnv_RealShell_UnsetExpandsEmpty(t *testing.T) {
	t.Parallel()

	m := MCPConfig{Env: map[string]string{
		"FORGEJO_ACCESS_TOKEN": "$FORGJO_TOKEN",
	}}
	got, err := m.ResolvedEnv(realShellResolver(nil))
	require.NoError(t, err, "unset var must expand to empty, not error")
	require.Equal(t, []string{"FORGEJO_ACCESS_TOKEN="}, got)
}

func TestResolvedEnv_RealShell_ColonQuestionIsStrict(t *testing.T) {
	t.Parallel()

	m := MCPConfig{Env: map[string]string{
		"FORGEJO_ACCESS_TOKEN": "${FORGJO_TOKEN:?set FORGJO_TOKEN}",
	}}
	got, err := m.ResolvedEnv(realShellResolver(nil))
	require.Error(t, err, "${VAR:?msg} must error when VAR is unset")
	require.Nil(t, got)
	msg := err.Error()
	require.Contains(t, msg, "FORGEJO_ACCESS_TOKEN")
	require.Contains(t, msg, "${FORGJO_TOKEN:?set FORGJO_TOKEN}")
	require.Contains(t, msg, "set FORGJO_TOKEN")
}

func TestResolvedEnv_RealShell_FailureDetail(t *testing.T) {
	t.Parallel()

	missing := filepath.ToSlash(filepath.Join(t.TempDir(), "definitely-not-here"))
	m := MCPConfig{Env: map[string]string{
		"FORGEJO_ACCESS_TOKEN": fmt.Sprintf("$(cat %s)", missing),
	}}

	_, err := m.ResolvedEnv(realShellResolver(nil))
	require.Error(t, err)
	msg := err.Error()
	require.Contains(t, msg, "FORGEJO_ACCESS_TOKEN", "must identify the failing env var")
	require.Contains(t, msg, missing, "must include the template so users see what failed")

	lower := strings.ToLower(msg)
	hasDetail := strings.Contains(lower, "exit status") ||
		strings.Contains(lower, "no such file") ||
		strings.Contains(lower, "cannot find")
	require.True(t, hasDetail, "must surface inner error detail: %s", msg)
}

func TestResolvedHeaders_RealShell_FailurePreservesOriginal(t *testing.T) {
	t.Parallel()

	m := MCPConfig{Headers: map[string]string{
		"Authorization": "Bearer $(false)",
		"X-Static":      "kept",
	}}
	orig := maps.Clone(m.Headers)

	got, err := m.ResolvedHeaders(realShellResolver(nil))
	require.Error(t, err)
	require.Nil(t, got, "headers map must be nil on failure")
	require.Contains(t, err.Error(), "header Authorization")
	require.Equal(t, orig, m.Headers, "receiver Headers must be preserved")
}

func TestResolvedHeaders_RealShell_DropEmpty(t *testing.T) {
	t.Parallel()

	t.Run("unset $VAR is absent", func(t *testing.T) {
		t.Parallel()
		m := MCPConfig{Headers: map[string]string{
			"X-Missing": "$MCP_HEADER_NEVER_SET",
			"X-Kept":    "present",
		}}
		got, err := m.ResolvedHeaders(realShellResolver(nil))
		require.NoError(t, err)
		_, present := got["X-Missing"]
		require.False(t, present, "unset bare $VAR → empty → header dropped")
		require.Equal(t, "present", got["X-Kept"])
	})

	t.Run("literal empty string is absent", func(t *testing.T) {
		t.Parallel()
		m := MCPConfig{Headers: map[string]string{
			"X-Custom": "",
			"X-Kept":   "present",
		}}
		got, err := m.ResolvedHeaders(realShellResolver(nil))
		require.NoError(t, err)
		_, present := got["X-Custom"]
		require.False(t, present, "literal empty-string header must be dropped")
		require.Equal(t, "present", got["X-Kept"])
	})

	t.Run("$(echo) is absent", func(t *testing.T) {
		t.Parallel()
		m := MCPConfig{Headers: map[string]string{
			"X-Empty": "$(echo)",
			"X-Kept":  "present",
		}}
		got, err := m.ResolvedHeaders(realShellResolver(nil))
		require.NoError(t, err)
		_, present := got["X-Empty"]
		require.False(t, present, "$(echo) → empty → header dropped")
		require.Equal(t, "present", got["X-Kept"])
	})

	t.Run("$(false) errors and does not mutate", func(t *testing.T) {
		t.Parallel()
		m := MCPConfig{Headers: map[string]string{
			"X-Broken": "$(false)",
			"X-Kept":   "present",
		}}
		orig := maps.Clone(m.Headers)

		got, err := m.ResolvedHeaders(realShellResolver(nil))
		require.Error(t, err)
		require.Empty(t, got, "map must be nil/empty on failure, not a partial")
		require.Contains(t, err.Error(), "header X-Broken")
		require.Equal(t, orig, m.Headers, "receiver Headers must be preserved")
	})
}

func TestResolvedArgs_RealShell(t *testing.T) {
	t.Parallel()

	t.Run("success expands each element", func(t *testing.T) {
		t.Parallel()
		m := MCPConfig{Args: []string{"--token", "$(echo shh)", "--host", "example.com"}}
		got, err := m.ResolvedArgs(realShellResolver(nil))
		require.NoError(t, err)
		require.Equal(t, []string{"--token", "shh", "--host", "example.com"}, got)
	})

	t.Run("failure identifies offending index", func(t *testing.T) {
		t.Parallel()
		m := MCPConfig{Args: []string{"--token", "$(false)"}}
		orig := slices.Clone(m.Args)

		got, err := m.ResolvedArgs(realShellResolver(nil))
		require.Error(t, err)
		require.Nil(t, got)
		require.Contains(t, err.Error(), "arg 1")
		require.Equal(t, orig, m.Args, "receiver Args must be preserved")
	})

	t.Run("nil args returns nil, no error", func(t *testing.T) {
		t.Parallel()
		m := MCPConfig{}
		got, err := m.ResolvedArgs(realShellResolver(nil))
		require.NoError(t, err)
		require.Nil(t, got)
	})
}

// TestMCPConfig_IdentityResolver pins the client-mode contract: every
// Resolved* method round-trips the template verbatim and never errors
// on unset variables. Local expansion would double-expand when the
// server does its own — this has to stay a pure pass-through.
func TestMCPConfig_IdentityResolver(t *testing.T) {
	t.Parallel()

	m := MCPConfig{
		Command: "$CMD",
		Args:    []string{"--token", "$MCP_MISSING_TOKEN", "$(vault read -f secret)"},
		Env: map[string]string{
			"TOKEN": "$(cat /run/secrets/x)",
			"HOST":  "$MCP_MISSING_HOST",
		},
		Headers: map[string]string{
			"Authorization": "Bearer $(vault read -f token)",
		},
		URL: "https://$MCP_HOST/$(vault read -f path)",
	}
	r := IdentityResolver()

	args, err := m.ResolvedArgs(r)
	require.NoError(t, err)
	require.Equal(t, m.Args, args)

	envs, err := m.ResolvedEnv(r)
	require.NoError(t, err)
	require.Equal(t, []string{
		"HOST=$MCP_MISSING_HOST",
		"TOKEN=$(cat /run/secrets/x)",
	}, envs)

	headers, err := m.ResolvedHeaders(r)
	require.NoError(t, err)
	require.Equal(t, m.Headers, headers)

	u, err := m.ResolvedURL(r)
	require.NoError(t, err)
	require.Equal(t, m.URL, u)
}
