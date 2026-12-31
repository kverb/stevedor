package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSelfCgroupV2Dir(t *testing.T) {
	dir := t.TempDir()
	cgFile := filepath.Join(dir, "cgroup")
	if err := os.WriteFile(cgFile, []byte("0::/system.slice/stevedor-archive.service\n"), 0644); err != nil {
		t.Fatal(err)
	}
	got := selfCgroupV2Dir(cgFile, "/sys/fs/cgroup")
	want := "/sys/fs/cgroup/system.slice/stevedor-archive.service"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestReadHostTelemetryFromCgroupV2(t *testing.T) {
	dir := t.TempDir()
	cgDir := filepath.Join(dir, "cg")
	if err := os.MkdirAll(cgDir, 0755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(cgDir, "memory.current"), []byte("17235111936\n"), 0644)
	os.WriteFile(filepath.Join(cgDir, "memory.max"), []byte("27917287424\n"), 0644)
	os.WriteFile(filepath.Join(cgDir, "memory.events"), []byte("low 0\nhigh 0\nmax 1\noom 2\noom_kill 3\n"), 0644)
	meminfo := filepath.Join(dir, "meminfo")
	os.WriteFile(meminfo, []byte("MemTotal:       33554432 kB\nMemAvailable:   16777216 kB\n"), 0644)
	loadavg := filepath.Join(dir, "loadavg")
	os.WriteFile(loadavg, []byte("9.84 8.50 7.12 10/250 12345\n"), 0644)

	got := readHostTelemetryFrom(cgDir, meminfo, loadavg)
	if got.MemBytes != 17235111936 {
		t.Fatalf("MemBytes = %d", got.MemBytes)
	}
	if got.MemLimitBytes != 27917287424 {
		t.Fatalf("MemLimitBytes = %d", got.MemLimitBytes)
	}
	if !got.HasOOM || got.OOMKills != 3 {
		t.Fatalf("OOMKills = %d (has=%v)", got.OOMKills, got.HasOOM)
	}
	if !got.HasLoad || formatLoad1m(got.Load1m) != "9.84" {
		t.Fatalf("Load1m = %v (has=%v)", got.Load1m, got.HasLoad)
	}
}

func TestReadHostTelemetryFallbackWhenMaxUnlimited(t *testing.T) {
	dir := t.TempDir()
	cgDir := filepath.Join(dir, "cg")
	os.MkdirAll(cgDir, 0755)
	os.WriteFile(filepath.Join(cgDir, "memory.current"), []byte("1073741824\n"), 0644)
	os.WriteFile(filepath.Join(cgDir, "memory.max"), []byte("max\n"), 0644)
	meminfo := filepath.Join(dir, "meminfo")
	os.WriteFile(meminfo, []byte("MemTotal:       16777216 kB\nMemAvailable:    8388608 kB\n"), 0644)

	got := readHostTelemetryFrom(cgDir, meminfo, filepath.Join(dir, "missing"))
	if got.MemLimitBytes != 16777216*1024 {
		t.Fatalf("MemLimitBytes = %d, want %d", got.MemLimitBytes, 16777216*1024)
	}
	if got.HasLoad {
		t.Fatalf("expected HasLoad=false")
	}
}

func TestSampleCPUPct(t *testing.T) {
	cpuSampleMu.Lock()
	hasLastSample = false
	cpuSampleMu.Unlock()

	t0 := time.Unix(1700000000, 0)
	if _, ok := sampleCPUPct(t0, 10_000_000, 8); ok {
		t.Fatal("first sample should not return pct")
	}
	// 10s elapsed, 8 CPUs -> max 80_000_000 usec. Used 40_000_000 usec = 50%.
	pct, ok := sampleCPUPct(t0.Add(10*time.Second), 50_000_000, 8)
	if !ok || pct != 50 {
		t.Fatalf("got pct=%d ok=%v, want 50 true", pct, ok)
	}
}
