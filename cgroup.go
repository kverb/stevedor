package main

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type hostTelemetry struct {
	MemBytes      int64
	MemLimitBytes int64
	OOMKills      int64
	HasOOM        bool
	Load1m        float64
	HasLoad       bool
	CPUPct        int
	HasCPU        bool
}

var (
	cpuSampleMu   sync.Mutex
	lastCPUTime   time.Time
	lastCPUUsec   int64
	hasLastSample bool
)

func collectHostTelemetry() hostTelemetry {
	cgDir := selfCgroupV2Dir("/proc/self/cgroup", "/sys/fs/cgroup")
	t := readHostTelemetryFrom(cgDir, "/proc/meminfo", "/proc/loadavg")
	if usec, ok := readCPUUsageUsec(cgDir); ok {
		if pct, valid := sampleCPUPct(time.Now(), usec, runtime.NumCPU()); valid {
			t.CPUPct = pct
			t.HasCPU = true
		}
	}
	return t
}

func selfCgroupV2Dir(procCgroupPath, cgroupRoot string) string {
	b, err := os.ReadFile(procCgroupPath)
	if err != nil {
		return cgroupRoot
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "0::") {
			rel := strings.TrimSpace(strings.TrimPrefix(line, "0::"))
			if rel == "" || rel == "/" {
				return cgroupRoot
			}
			return filepath.Join(cgroupRoot, strings.TrimPrefix(rel, "/"))
		}
	}
	return cgroupRoot
}

func readHostTelemetryFrom(cgDir, meminfoPath, loadavgPath string) hostTelemetry {
	var t hostTelemetry
	hostTotal, hostUsed := readProcMeminfo(meminfoPath)

	if v, ok := readInt64File(filepath.Join(cgDir, "memory.current")); ok && v >= 0 {
		t.MemBytes = v
	} else if hostUsed > 0 {
		t.MemBytes = hostUsed
	}

	cgMax, hasCgMax := readCgroupMemMax(filepath.Join(cgDir, "memory.max"))
	switch {
	case hasCgMax && hostTotal > 0:
		t.MemLimitBytes = min(cgMax, hostTotal)
	case hasCgMax:
		t.MemLimitBytes = cgMax
	case hostTotal > 0:
		t.MemLimitBytes = hostTotal
	}

	if oom, ok := readKeyedInt64(filepath.Join(cgDir, "memory.events"), "oom_kill"); ok && oom >= 0 {
		t.OOMKills = oom
		t.HasOOM = true
	}

	if load1, ok := readLoadAvg1m(loadavgPath); ok {
		t.Load1m = load1
		t.HasLoad = true
	}
	return t
}

func readInt64File(path string) (int64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func readCgroupMemMax(path string) (int64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

func readKeyedInt64(path, key string) (int64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == key {
			v, err := strconv.ParseInt(fields[1], 10, 64)
			if err == nil {
				return v, true
			}
		}
	}
	return 0, false
}

func readCPUUsageUsec(cgDir string) (int64, bool) {
	return readKeyedInt64(filepath.Join(cgDir, "cpu.stat"), "usage_usec")
}

func sampleCPUPct(now time.Time, usageUsec int64, cpus int) (int, bool) {
	cpuSampleMu.Lock()
	defer cpuSampleMu.Unlock()
	if !hasLastSample {
		lastCPUTime = now
		lastCPUUsec = usageUsec
		hasLastSample = true
		return 0, false
	}
	dt := now.Sub(lastCPUTime)
	if dt < time.Second || usageUsec < lastCPUUsec || cpus <= 0 {
		if usageUsec < lastCPUUsec {
			lastCPUTime = now
			lastCPUUsec = usageUsec
		}
		return 0, false
	}
	deltaUsec := usageUsec - lastCPUUsec
	lastCPUTime = now
	lastCPUUsec = usageUsec
	pct := float64(deltaUsec) / (float64(dt.Microseconds()) * float64(cpus)) * 100.0
	if math.IsNaN(pct) || math.IsInf(pct, 0) {
		return 0, false
	}
	rounded := int(math.Round(pct))
	if rounded < 0 {
		rounded = 0
	}
	if rounded > 100 {
		rounded = 100
	}
	return rounded, true
}

func readProcMeminfo(path string) (totalBytes, usedBytes int64) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	var totalKB, availKB int64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			if v, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				totalKB = v
			}
		case "MemAvailable:":
			if v, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				availKB = v
			}
		}
	}
	totalBytes = totalKB * 1024
	if totalKB > 0 && availKB >= 0 && totalKB >= availKB {
		usedBytes = (totalKB - availKB) * 1024
	}
	return totalBytes, usedBytes
}

func readLoadAvg1m(path string) (float64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return v, true
}

func formatLoad1m(v float64) string {
	return fmt.Sprintf("%.2f", v)
}
