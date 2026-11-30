//go:build linux

package health

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"time"

	"golang.org/x/sys/unix"
)

func collectSystemSnapshot(ctx context.Context) (Snapshot, error) {
	cpuBeforeRaw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read /proc/stat: %w", err)
	}
	cpuBefore, err := parseProcStatCPU(string(cpuBeforeRaw))
	if err != nil {
		return Snapshot{}, err
	}

	if err := sleepWithContext(ctx, DefaultCPUWindow); err != nil {
		return Snapshot{}, err
	}

	cpuAfterRaw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read /proc/stat second sample: %w", err)
	}
	cpuAfter, err := parseProcStatCPU(string(cpuAfterRaw))
	if err != nil {
		return Snapshot{}, err
	}

	memRaw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read /proc/meminfo: %w", err)
	}
	memStats, err := parseProcMeminfo(string(memRaw))
	if err != nil {
		return Snapshot{}, err
	}

	diskStats, err := collectLinuxDisk("/")
	if err != nil {
		return Snapshot{}, err
	}

	loadRaw, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read /proc/loadavg: %w", err)
	}
	loadAvg, err := parseProcLoadavg(string(loadRaw))
	if err != nil {
		return Snapshot{}, err
	}

	uptimeRaw, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read /proc/uptime: %w", err)
	}
	uptimeSecs, err := parseProcUptime(string(uptimeRaw))
	if err != nil {
		return Snapshot{}, err
	}

	return Snapshot{
		OS:            runtime.GOOS,
		CPUPercent:    computeCPUPercent(cpuBefore, cpuAfter),
		Memory:        memStats,
		Disk:          diskStats,
		Load:          loadAvg,
		UptimeSeconds: uptimeSecs,
		CollectedAt:   time.Now().UTC().Truncate(time.Second),
	}, nil
}

func collectLinuxDisk(path string) (DiskStats, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return DiskStats{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	if stat.Bsize <= 0 {
		return DiskStats{}, fmt.Errorf("statfs %s invalid block size %d", path, stat.Bsize)
	}
	blockSize := uint64(stat.Bsize)
	total := stat.Blocks * blockSize
	free := stat.Bfree * blockSize
	var used uint64
	if total > free {
		used = total - free
	}
	return DiskStats{
		Path:        path,
		UsedBytes:   used,
		TotalBytes:  total,
		UsedPercent: calcPercent(used, total),
	}, nil
}
