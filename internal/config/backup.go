package config

import (
	"encoding/json"
	"os"
)

// EnsureGlobalBackup keeps a rollback snapshot of the global config beside it.
// The load path can migrate and repair fields, and a first write after a
// manual edit must not be the moment the previous contents are lost. An
// existing valid backup is left untouched; a missing or corrupt one is
// replaced with the current (valid) file.
func EnsureGlobalBackup() error {
	store := &ConfigStore{globalDataPath: GlobalConfigData()}
	unlock, err := store.lockConfig(ScopeGlobal)
	if err != nil {
		return err
	}
	defer unlock()
	return ensureGlobalBackupLocked()
}

// ensureGlobalBackupLocked assumes the caller holds the global config lock.
func ensureGlobalBackupLocked() error {
	main := GlobalConfigData()
	data, err := os.ReadFile(main)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var probe map[string]any
	if json.Unmarshal(data, &probe) != nil {
		return nil
	}
	bak := main + ".bak"
	if existing, err := os.ReadFile(bak); err == nil {
		var probe map[string]any
		if json.Unmarshal(existing, &probe) == nil {
			return nil
		}
	}
	return copyFile(main, bak)
}
