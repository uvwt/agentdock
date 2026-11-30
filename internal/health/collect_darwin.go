//go:build darwin

package health

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

func collectSystemSnapshot(ctx context.Context) (Snapshot, error) {
	totalMem, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return Snapshot{}, fmt.Errorf("sysctl hw.memsize: %w", err)
	}

	loadRaw, err := unix.SysctlRaw("vm.loadavg")
	if err != nil {
		return Snapshot{}, fmt.Errorf("sysctl vm.loadavg: %w", err)
	}
	loadAvg, err := parseDarwinLoadavg(loadRaw)
	if err != nil {
		return Snapshot{}, err
	}

	uptimeSecs, err := collectDarwinUptime()
	if err != nil {
		return Snapshot{}, err
	}

	diskStats, err := collectDarwinDisk()
	if err != nil {
		return Snapshot{}, err
	}

	// macOS 发布链路全程使用 CGO_ENABLED=0，无法直接调用 Mach C API。
	// 并行执行内置轻量工具 vm_stat 与 iostat（-n 0 不扫描磁盘、不枚举进程），
	// 总耗时约 1.1s，在 2s 硬超时内稳定拿到真实窗口 CPU 与活动内存。
	var (
		memStats   MemoryStats
		memErr     error
		cpuPercent float64
		cpuErr     error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		out, runErr := exec.CommandContext(ctx, "/usr/bin/vm_stat").Output()
		if runErr != nil {
			memErr = fmt.Errorf("run vm_stat: %w", runErr)
			return
		}
		memStats, memErr = parseDarwinVMStat(string(out), totalMem)
	}()
	go func() {
		defer wg.Done()
		out, runErr := exec.CommandContext(ctx, "/usr/sbin/iostat", "-n", "0", "-c", "2", "-w", "1").Output()
		if runErr != nil {
			cpuErr = fmt.Errorf("run iostat: %w", runErr)
			return
		}
		cpuPercent, cpuErr = parseDarwinIOStatCPU(string(out))
	}()
	wg.Wait()

	if memErr != nil {
		return Snapshot{}, memErr
	}
	if cpuErr != nil {
		return Snapshot{}, cpuErr
	}

	return Snapshot{
		OS:            runtime.GOOS,
		CPUPercent:    cpuPercent,
		Memory:        memStats,
		Disk:          diskStats,
		Load:          loadAvg,
		UptimeSeconds: uptimeSecs,
		CollectedAt:   time.Now().UTC().Truncate(time.Second),
	}, nil
}

func collectDarwinUptime() (uint64, error) {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return 0, fmt.Errorf("sysctl kern.boottime: %w", err)
	}
	boot := time.Unix(int64(tv.Sec), int64(tv.Usec)*1000)
	delta := time.Since(boot)
	if delta < 0 {
		return 0, nil
	}
	return uint64(delta.Seconds()), nil
}

func collectDarwinDisk() (DiskStats, error) {
	// APFS 下根挂载 / 只是只读系统快照卷，真实用户存储占用位于 /System/Volumes/Data。
	if stats, err := statDarwinDisk("/System/Volumes/Data"); err == nil {
		return stats, nil
	}
	return statDarwinDisk("/")
}

func statDarwinDisk(path string) (DiskStats, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return DiskStats{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	blockSize := uint64(stat.Bsize)
	total := stat.Blocks * blockSize
	// APFS 上 Bfree 包含可供系统回收但对普通用户不可直接看到的保留块，
	// 使用 Bavail 与 Finder / df 容量百分比语义保持一致。
	avail := stat.Bavail * blockSize
	var used uint64
	if total > avail {
		used = total - avail
	}
	return DiskStats{
		Path:        path,
		UsedBytes:   used,
		TotalBytes:  total,
		UsedPercent: calcPercent(used, total),
	}, nil
}
