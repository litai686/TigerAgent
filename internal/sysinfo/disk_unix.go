//go:build linux || darwin

package sysinfo

import "syscall"

// diskSpace reports total and available bytes of the filesystem holding path.
func diskSpace(path string) (total, available uint64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0
	}
	blockSize := uint64(st.Bsize)
	return uint64(st.Blocks) * blockSize, uint64(st.Bavail) * blockSize
}
