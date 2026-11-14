//go:build windows

package sysinfo

import (
	"syscall"
	"unsafe"
)

var procGetDiskFreeSpaceEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW")

// diskSpace reports total and available bytes of the volume holding path.
// The available figure is quota-aware (the same number Explorer shows).
func diskSpace(path string) (total, available uint64) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0
	}
	var freeToCaller, totalBytes, freeTotal uint64
	r1, _, _ := procGetDiskFreeSpaceEx.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&freeToCaller)),
		uintptr(unsafe.Pointer(&totalBytes)),
		uintptr(unsafe.Pointer(&freeTotal)),
	)
	if r1 == 0 {
		return 0, 0
	}
	return totalBytes, freeToCaller
}
