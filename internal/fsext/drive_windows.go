//go:build windows

package fsext

import (
	"cmp"
	"os"
	"path/filepath"
)

func WindowsWorkingDirDrive() string {
	if cwd, err := os.Getwd(); err == nil {
		return filepath.VolumeName(cwd)
	}
	return WindowsSystemDrive()
}

func WindowsSystemDrive() string {
	systemRoot := cmp.Or(os.Getenv("SYSTEMROOT"), os.Getenv("WINDIR"))
	return filepath.VolumeName(systemRoot)
}
