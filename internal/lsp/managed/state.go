package managed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/lock"
)

const stateSchemaVersion = 1

// RuntimeState records the runtime that was used for an installation.
type RuntimeState struct {
	Kind    string `json:"kind"`
	Version string `json:"version,omitempty"`
	Source  string `json:"source,omitempty"` // system or managed
	Path    string `json:"path,omitempty"`
}

// ServerState is the persisted record for one managed server.
type ServerState struct {
	Name            string            `json:"name"`
	ActiveVersion   string            `json:"active_version,omitempty"`
	PreviousVersion string            `json:"previous_version,omitempty"`
	Command         string            `json:"command,omitempty"`
	Args            []string          `json:"args,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	Entry           string            `json:"entry,omitempty"`
	Runtime         RuntimeState      `json:"runtime,omitempty"`
	InstalledAt     time.Time         `json:"installed_at,omitempty"`
	SHA256          string            `json:"sha256,omitempty"`
}

type stateFile struct {
	SchemaVersion int                    `json:"schema_version"`
	Servers       map[string]ServerState `json:"servers"`
}

func newStateFile() stateFile {
	return stateFile{SchemaVersion: stateSchemaVersion, Servers: map[string]ServerState{}}
}

func loadState(root string) (stateFile, error) {
	path := filepath.Join(root, "state.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return newStateFile(), nil
		}
		return newStateFile(), err
	}
	var st stateFile
	if err := json.Unmarshal(data, &st); err != nil {
		return newStateFile(), fmt.Errorf("parse %s: %w", path, err)
	}
	if st.SchemaVersion != stateSchemaVersion {
		return newStateFile(), fmt.Errorf("unsupported state schema %d", st.SchemaVersion)
	}
	if st.Servers == nil {
		st.Servers = map[string]ServerState{}
	}
	return st, nil
}

func saveStateAtomic(root string, st stateFile) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(root, ".state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(root, "state.json"))
}

// updateState serialises in-process and cross-process read/modify/write.
func (m *Manager) updateState(ctx context.Context, fn func(*stateFile) error) error {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()

	locksDir := filepath.Join(m.root, ".locks")
	if err := os.MkdirAll(locksDir, 0o700); err != nil {
		return err
	}
	release, err := lock.File(ctx, filepath.Join(locksDir, "state.lock"))
	if err != nil {
		return err
	}
	defer release()

	st, err := loadState(m.root)
	if err != nil {
		// A corrupt state file is backed up and rebuilt rather than
		// silently discarding the installation records.
		path := filepath.Join(m.root, "state.json")
		if data, readErr := os.ReadFile(path); readErr == nil {
			_ = os.WriteFile(path+".bak", data, 0o600)
		}
		st = newStateFile()
	}
	if err := fn(&st); err != nil {
		return err
	}
	return saveStateAtomic(m.root, st)
}

func (m *Manager) readState() (stateFile, error) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return loadState(m.root)
}
