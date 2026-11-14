//go:build windows

package sysinfo

import (
	"syscall"
	"unsafe"
)

// memoryStatusEx mirrors MEMORYSTATUSEX from <winbase.h>. Field order and
// widths matter: GlobalMemoryStatusEx writes straight into this struct.
type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

var procGlobalMemoryStatusEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// osMemory reports physical memory through GlobalMemoryStatusEx.
func osMemory() (total, used uint64) {
	var status memoryStatusEx
	status.Length = uint32(unsafe.Sizeof(status))
	r1, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&status)))
	if r1 == 0 {
		return 0, 0
	}
	total = status.TotalPhys
	if status.AvailPhys < status.TotalPhys {
		used = status.TotalPhys - status.AvailPhys
	} else {
		used = total
	}
	return total, used
}
