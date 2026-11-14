// Package sysinfo collects the hardware/OS facts the desktop home page
// shows. Everything here describes the machine running the server: the
// desktop is only a remote UI, so "how much RAM / disk is there" must be
// answered for the host that actually runs the agent.
package sysinfo

import (
	"bufio"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Info is the snapshot returned by GET /v1/system/info. Field names mirror
// the desktop's SystemInfo struct so the frontend renders it unchanged.
type Info struct {
	Hostname         string  `json:"hostname"`
	OS               string  `json:"os"`
	Arch             string  `json:"arch"`
	CPUModel         string  `json:"cpu_model"`
	CPUPhysicalCores int     `json:"cpu_physical_cores"`
	CPULogicalCores  int     `json:"cpu_logical_cores"`
	CPUUsage         float64 `json:"cpu_usage"` // 0..1；0 也可能是真的空闲，未知平台恒为 0
	TotalRAM         uint64  `json:"total_ram"`
	UsedRAM          uint64  `json:"used_ram"`
	DiskTotal        uint64  `json:"disk_total"`
	DiskUsed         uint64  `json:"disk_used"`
	DiskAvailable    uint64  `json:"disk_available"`
	UptimeSeconds    int64   `json:"uptime_seconds"`
}

// Get returns a fresh snapshot. Cheap fields are collected every call; CPU
// usage comes from a 1s background sampler so requests never block on it
// (desktop polls this endpoint every few seconds for the status bar).
func Get() Info {
	info := Info{
		OS:               runtime.GOOS,
		Arch:             runtime.GOARCH,
		CPULogicalCores:  runtime.NumCPU(),
		CPUPhysicalCores: physicalCores(),
		CPUModel:         cpuModel(),
	}
	if host, err := os.Hostname(); err == nil {
		info.Hostname = host
	}
	info.TotalRAM, info.UsedRAM = osMemory()
	info.CPUUsage = cpuUsage()
	info.UptimeSeconds = int64(time.Since(startTime).Seconds())

	info.DiskTotal, info.DiskAvailable = diskSpace(diskProbePath())
	if info.DiskAvailable <= info.DiskTotal {
		info.DiskUsed = info.DiskTotal - info.DiskAvailable
	}
	return info
}

// diskProbePath returns a directory on the volume the server writes its
// data to (cache / logs / sessions). The UI reports that volume's capacity.
func diskProbePath() string {
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return dir
	}
	if dir, err := os.UserHomeDir(); err == nil && dir != "" {
		return dir
	}
	if dir, err := os.Getwd(); err == nil {
		return dir
	}
	return "."
}

var startTime = time.Now()

func physicalCores() int {
	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			scanner := bufio.NewScanner(strings.NewReader(string(data)))
			for scanner.Scan() {
				line := scanner.Text()
				if strings.HasPrefix(line, "cpu cores") {
					if _, value, ok := strings.Cut(line, ":"); ok {
						if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && n > 0 {
							return n
						}
					}
				}
			}
		}
	}
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("sysctl", "-n", "hw.physicalcpu").Output(); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(out))); err == nil && n > 0 {
				return n
			}
		}
	}
	return runtime.NumCPU()
}

func cpuModel() string {
	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			scanner := bufio.NewScanner(strings.NewReader(string(data)))
			for scanner.Scan() {
				line := scanner.Text()
				if strings.HasPrefix(line, "model name") || strings.HasPrefix(line, "Hardware") {
					if _, value, ok := strings.Cut(line, ":"); ok {
						if model := strings.TrimSpace(value); model != "" {
							return model
						}
					}
				}
			}
		}
	}
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output(); err == nil {
			if model := strings.TrimSpace(string(out)); model != "" {
				return model
			}
		}
	}
	if model := strings.TrimSpace(os.Getenv("PROCESSOR_IDENTIFIER")); model != "" {
		return model
	}
	return ""
}

// cpuUsage reports the system-wide CPU utilisation as a fraction (0..1).
// The sampler runs once in the background and updates lastCPUUsage each
// second; readCPUTimes is implemented per platform, and platforms without a
// sampler report 0 (the UI treats it as unknown).
func cpuUsage() float64 {
	samplerOnce.Do(startCPUSampler)
	samplerMu.Lock()
	defer samplerMu.Unlock()
	return lastCPUUsage
}

var (
	samplerOnce  sync.Once
	samplerMu    sync.Mutex
	lastCPUUsage float64
)

func startCPUSampler() {
	go func() {
		prevTotal, prevIdle, ok := readCPUTimes()
		if !ok {
			return
		}
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for range ticker.C {
			total, idle, ok := readCPUTimes()
			if !ok {
				continue
			}
			dTotal := total - prevTotal
			dIdle := idle - prevIdle
			prevTotal, prevIdle = total, idle
			if dTotal == 0 || dIdle > dTotal {
				continue
			}
			samplerMu.Lock()
			lastCPUUsage = float64(dTotal-dIdle) / float64(dTotal)
			samplerMu.Unlock()
		}
	}()
}
