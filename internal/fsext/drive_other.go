//go:build !windows

package fsext

func WindowsWorkingDirDrive() string {
	panic("cannot call fsext.WindowsWorkingDirDrive() on non-Windows OS")
}

func WindowsSystemDrive() string {
	panic("cannot call fsext.WindowsSystemDrive() on non-Windows OS")
}
