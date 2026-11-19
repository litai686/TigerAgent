package managed

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCatalogIsValid(t *testing.T) {
	seen := map[string]bool{}
	for _, mf := range Catalog() {
		if mf.Name == "" || mf.Package.Name == "" || mf.Package.Version == "" {
			t.Fatalf("incomplete manifest: %+v", mf)
		}
		if mf.License == "" || mf.Source == "" {
			t.Fatalf("manifest %s is missing license/source", mf.Name)
		}
		if seen[mf.Name] {
			t.Fatalf("duplicate manifest %s", mf.Name)
		}
		seen[mf.Name] = true
	}
	if !seen["vtsls"] || !seen["gopls"] {
		t.Fatalf("expected core manifests in catalog")
	}
}

func TestVersionAtLeast(t *testing.T) {
	tests := []struct {
		current, minimum string
		want             bool
	}{
		{"22.14.0", "20", true},
		{"18.0.0", "20", false},
		{"v24.15.0", "18", true},
		{"3.13.0", "3.9", true},
		{"go1.26.4", "1.21", true},
		{"", "1.0", false},
	}
	for _, tt := range tests {
		if got := VersionAtLeast(tt.current, tt.minimum); got != tt.want {
			t.Errorf("VersionAtLeast(%q, %q) = %v, want %v", tt.current, tt.minimum, got, tt.want)
		}
	}
}

func TestStateRoundTrip(t *testing.T) {
	m := New(t.TempDir())
	now := time.Now().UTC().Truncate(time.Second)
	if err := m.updateState(context.Background(), func(st *stateFile) error {
		st.Servers["vtsls"] = ServerState{
			Name:          "vtsls",
			ActiveVersion: "0.3.0",
			Command:       "/tmp/node",
			Args:          []string{"/tmp/vtsls.js", "--stdio"},
			InstalledAt:   now,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, err := m.readState()
	if err != nil {
		t.Fatal(err)
	}
	got := st.Servers["vtsls"]
	if got.ActiveVersion != "0.3.0" || got.Command != "/tmp/node" {
		t.Fatalf("unexpected state: %+v", got)
	}
}

func TestStatusMissingRuntime(t *testing.T) {
	m := New(t.TempDir())
	m.lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	status, ok := m.Status("vtsls")
	if !ok {
		t.Fatal("vtsls should be in the catalog")
	}
	if status.Installed {
		t.Fatalf("vtsls should not be installed: %+v", status)
	}
	if status.Reason != "missing_runtime" {
		t.Fatalf("reason = %q, want missing_runtime", status.Reason)
	}
	if status.Guide == nil {
		t.Fatal("missing runtime should carry a guide")
	}
}

func TestResolveSystemInstall(t *testing.T) {
	m := New(t.TempDir())
	m.lookPath = func(name string) (string, error) {
		if name == "vtsls" {
			return "/usr/local/bin/vtsls", nil
		}
		return "", os.ErrNotExist
	}
	resolved, ok := m.Resolve("vtsls")
	if !ok {
		t.Fatal("expected system vtsls to resolve")
	}
	if resolved.Command != "/usr/local/bin/vtsls" || resolved.Managed {
		t.Fatalf("unexpected resolved server: %+v", resolved)
	}
}

// A server already installed system-wide must not be offered as "install"
// in the catalog: that fix surfaced an install button next to a connected
// client (e.g. gopls from ~/go/bin).
func TestCatalogSkipsInstallFixForSystemInstall(t *testing.T) {
	m := New(t.TempDir())
	m.lookPath = func(name string) (string, error) {
		if name == "vtsls" {
			return "/usr/local/bin/vtsls", nil
		}
		return "", os.ErrNotExist
	}
	for _, entry := range m.CatalogEntries() {
		if entry.Name != "vtsls" {
			continue
		}
		if entry.Fix != nil {
			t.Fatalf("system-installed vtsls should have no fix: %+v", entry.Fix)
		}
		return
	}
	t.Fatal("vtsls missing from catalog")
}

func TestNodeEntry(t *testing.T) {
	root := t.TempDir()
	pkgDir := filepath.Join(root, "node_modules", "@vtsls", "language-server")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"bin":{"vtsls":"bin/vtsls.js"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := nodeEntry(root, "@vtsls/language-server", "vtsls")
	if err != nil {
		t.Fatal(err)
	}
	if rel != "node_modules/@vtsls/language-server/bin/vtsls.js" {
		t.Fatalf("entry = %q", rel)
	}
}

func TestInstallPreviewAndRuntimeUnsupported(t *testing.T) {
	m := New(t.TempDir())
	plan, job, err := m.Install(context.Background(), InstallRequest{Name: "vtsls"})
	if err != nil {
		t.Fatal(err)
	}
	if plan == nil || job != nil || plan.Name != "vtsls" || plan.PlanID == "" {
		t.Fatalf("unexpected preview: plan=%+v job=%+v", plan, job)
	}
	if plan.ExpiresAt.Before(time.Now()) {
		t.Fatal("plan is already expired")
	}
	if _, _, err := m.Install(context.Background(), InstallRequest{Target: "runtime", Runtime: "node"}); err != ErrRuntimeInstallUnsupported {
		t.Fatalf("runtime install error = %v", err)
	}
}

func TestUninstallActiveWithPreviousRejected(t *testing.T) {
	m := New(t.TempDir())
	if err := m.updateState(context.Background(), func(st *stateFile) error {
		st.Servers["vtsls"] = ServerState{Name: "vtsls", ActiveVersion: "0.3.0", PreviousVersion: "0.2.0", Command: "/tmp/node"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Uninstall(context.Background(), UninstallRequest{Name: "vtsls", Version: "0.3.0", Confirm: true}); err == nil {
		t.Fatal("expected uninstall of active version to be rejected")
	}
}
