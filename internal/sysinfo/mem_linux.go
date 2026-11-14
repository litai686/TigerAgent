//go:build linux

package sysinfo

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

// osMemory reads MemTotal and derives used memory from MemAvailable, which is
// what every modern userland ("free -m") reports as the usable figure.
func osMemory() (total, used uint64) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	var totalKB, availableKB uint64
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	for scanner.Scan() {
		line := scanner.Text()
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			continue
		}
		n, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "MemTotal":
			totalKB = n
		case "MemAvailable":
			availableKB = n
		}
	}
	total = totalKB * 1024
	if availableKB > 0 && totalKB >= availableKB {
		used = (totalKB - availableKB) * 1024
	} else {
		used = total
	}
	return total, used
}
