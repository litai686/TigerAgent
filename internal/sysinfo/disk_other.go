//go:build !linux && !darwin && !windows

package sysinfo

func diskSpace(path string) (total, available uint64) {
	return 0, 0
}
