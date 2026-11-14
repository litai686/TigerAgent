//go:build windows

package sysinfo

import (
	"syscall"
	"unsafe"
)

// fileTime mirrors the two-DWORD FILETIME layout GetSystemTimes writes into.
type fileTime struct {
	low  uint32
	high uint32
}

var procGetSystemTimes = syscall.NewLazyDLL("kernel32.dll").NewProc("GetSystemTimes")

// readCPUTimes reports system-wide (total, idle) 100ns ticks. Kernel time
// includes idle time, so total = kernel + user.
func readCPUTimes() (total, idle uint64, ok bool) {
	var idleFT, kernelFT, userFT fileTime
	r1, _, _ := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idleFT)),
		uintptr(unsafe.Pointer(&kernelFT)),
		uintptr(unsafe.Pointer(&userFT)),
	)
	if r1 == 0 {
		return 0, 0, false
	}
	ticks := func(ft fileTime) uint64 { return uint64(ft.high)<<32 | uint64(ft.low) }
	kernel := ticks(kernelFT)
	user := ticks(userFT)
	idle = ticks(idleFT)
	total = kernel + user
	return total, idle, total > 0
}
