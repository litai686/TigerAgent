//go:build !linux && !windows

package sysinfo

// readCPUTimes is unavailable on this platform: CPU usage reports 0 and the
// UI treats it as unknown.
func readCPUTimes() (total, idle uint64, ok bool) {
	return 0, 0, false
}
