//go:build !linux && !darwin && !windows

package sysinfo

func osMemory() (total, used uint64) {
	return 0, 0
}
