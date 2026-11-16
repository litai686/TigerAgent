package backend

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tigerAgent/tigerAgent/internal/terminal"
)

func writeTerminalTargets(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_DATA", dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, terminalTargetsFile), []byte(body), 0o600))
}

func TestTerminalTargetsMissingFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_DATA", dir)
	b, _ := newTestBackend(t)
	infos, err := b.terminalTargetInfos()
	require.NoError(t, err)
	require.Len(t, infos, 1)
	require.Equal(t, LocalTerminalTargetID, infos[0].ID)
	require.Equal(t, terminal.TransportLocal, infos[0].Transport)

	target, err := b.terminalTarget(LocalTerminalTargetID)
	require.NoError(t, err)
	require.True(t, target.IsLocal())
}

func TestTerminalTargetsRedactionAndValidation(t *testing.T) {
	writeTerminalTargets(t, `{
	  "version": 1,
	  "targets": [
	    {"id":"prod","name":"Prod","host":"10.0.0.11","user":"deploy","auth":"key",
	     "key_path":"/home/deploy/.ssh/id_ed25519","host_key":"pin",
	     "host_key_fingerprint":"SHA256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	    {"id":"legacy","host":"192.168.1.20","user":"root","auth":"password",
	     "password":"$LEGACY_SSH_PASSWORD","disabled":true}
	  ]
	}`)
	t.Setenv("LEGACY_SSH_PASSWORD", "secret")

	b, _ := newTestBackend(t)
	infos, err := b.terminalTargetInfos()
	require.NoError(t, err)
	require.Len(t, infos, 3)
	require.Equal(t, LocalTerminalTargetID, infos[0].ID)
	require.Equal(t, terminal.TransportLocal, infos[0].Transport)
	require.Equal(t, "prod", infos[1].ID)
	require.Equal(t, "ssh", infos[1].Transport)
	require.Equal(t, "Prod", infos[1].Name)
	require.Equal(t, 22, infos[1].Port)
	require.Equal(t, "key", infos[1].Auth)
	require.True(t, infos[2].Disabled)

	raw, err := json.Marshal(infos)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "id_ed25519")
	require.NotContains(t, string(raw), "secret")
	require.NotContains(t, string(raw), "SHA256:")

	_, err = b.terminalTarget("legacy")
	require.ErrorIs(t, err, terminal.ErrTargetDisabled)
	_, err = b.terminalTarget("missing")
	require.ErrorIs(t, err, terminal.ErrTargetNotFound)
}

func TestTerminalTargetsInvalid(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "bad json", body: `{not json}`},
		{name: "bad version", body: `{"version":2,"targets":[]}`},
		{name: "bad id", body: `{"targets":[{"id":"Bad ID","host":"h","user":"u","auth":"password","password":"p"}]}`},
		{name: "duplicate id", body: `{"targets":[
			{"id":"x","host":"h1","user":"u","auth":"password","password":"p"},
			{"id":"x","host":"h2","user":"u","auth":"password","password":"p"}]}`},
		{name: "missing host", body: `{"targets":[{"id":"x","host":"","user":"u","auth":"password","password":"p"}]}`},
		{name: "host with scheme", body: `{"targets":[{"id":"x","host":"ssh://h","user":"u","auth":"password","password":"p"}]}`},
		{name: "bad port", body: `{"targets":[{"id":"x","host":"h","port":70000,"user":"u","auth":"password","password":"p"}]}`},
		{name: "missing key path", body: `{"targets":[{"id":"x","host":"h","user":"u","auth":"key"}]}`},
		{name: "missing password", body: `{"targets":[{"id":"x","host":"h","user":"u","auth":"password"}]}`},
		{name: "pin without fingerprint", body: `{"targets":[{"id":"x","host":"h","user":"u","auth":"password","password":"p","host_key":"pin"}]}`},
		{name: "keepalive too short", body: `{"targets":[{"id":"x","host":"h","user":"u","auth":"password","password":"p","keepalive_seconds":5}]}`},
		{name: "reserved local id", body: `{"targets":[{"id":"local","host":"h","user":"u","auth":"password","password":"p"}]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			writeTerminalTargets(t, tc.body)
			b, _ := newTestBackend(t)
			_, err := b.terminalTargetInfos()
			require.ErrorIs(t, err, terminal.ErrTargetsInvalid)
		})
	}
}

func TestTerminalTargetExpandsSecret(t *testing.T) {
	writeTerminalTargets(t, `{"targets":[{"id":"x","host":"h","user":"u","auth":"password","password":"$TEST_SSH_PASSWORD","keepalive_seconds":0}]}`)
	t.Setenv("TEST_SSH_PASSWORD", "s3cret")
	b, _ := newTestBackend(t)
	target, err := b.terminalTarget("x")
	require.NoError(t, err)
	require.Equal(t, "s3cret", target.Password)
	require.Zero(t, target.Keepalive)
}
