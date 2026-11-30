package health

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
)

type cpuTicks struct {
	idle  uint64
	total uint64
}

// parseProcStatCPU 解析 Linux /proc/stat 第一行聚合 CPU 计数。
// 至少包含 user nice system idle 四列，后续可选列（iowait/irq/softirq/steal 等）全部计入总量，
// 其中 idle 与 iowait 视为非忙碌时间。
func parseProcStatCPU(raw string) (cpuTicks, error) {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			return cpuTicks{}, fmt.Errorf("unexpected /proc/stat cpu line")
		}
		var total uint64
		var idle uint64
		for i, field := range fields[1:] {
			v, err := strconv.ParseUint(field, 10, 64)
			if err != nil {
				return cpuTicks{}, fmt.Errorf("parse /proc/stat field %d: %w", i, err)
			}
			total += v
			// 第 3 列是 idle，第 4 列是 iowait。
			if i == 3 || i == 4 {
				idle += v
			}
		}
		return cpuTicks{idle: idle, total: total}, nil
	}
	return cpuTicks{}, fmt.Errorf("/proc/stat missing aggregate cpu line")
}

func computeCPUPercent(before, after cpuTicks) float64 {
	if after.total <= before.total {
		return 0
	}
	totalDelta := after.total - before.total
	var idleDelta uint64
	if after.idle > before.idle {
		idleDelta = after.idle - before.idle
	}
	if idleDelta >= totalDelta {
		return 0
	}
	busyDelta := totalDelta - idleDelta
	return roundPercent((float64(busyDelta) / float64(totalDelta)) * 100)
}

// parseProcMeminfo 解析 Linux /proc/meminfo，优先使用 MemAvailable 计算真实已用内存，
// 避免把可回收的 page cache 误算为高内存占用；极旧内核缺失 MemAvailable 时回退估算。
func parseProcMeminfo(raw string) (MemoryStats, error) {
	values := make(map[string]uint64, 6)
	for _, line := range strings.Split(raw, "\n") {
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		switch key {
		case "MemTotal", "MemAvailable", "MemFree", "Buffers", "Cached", "SReclaimable":
		default:
			continue
		}
		fields := strings.Fields(line[colon+1:])
		if len(fields) == 0 {
			continue
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return MemoryStats{}, fmt.Errorf("parse /proc/meminfo %s: %w", key, err)
		}
		values[key] = kb * 1024
	}

	total, ok := values["MemTotal"]
	if !ok || total == 0 {
		return MemoryStats{}, fmt.Errorf("/proc/meminfo missing MemTotal")
	}

	avail, hasAvail := values["MemAvailable"]
	if !hasAvail {
		avail = values["MemFree"] + values["Buffers"] + values["Cached"] + values["SReclaimable"]
	}
	var used uint64
	if total > avail {
		used = total - avail
	}
	return MemoryStats{
		UsedBytes:   used,
		TotalBytes:  total,
		UsedPercent: calcPercent(used, total),
	}, nil
}

// parseProcLoadavg 解析 Linux /proc/loadavg 前三列（1m / 5m / 15m）。
func parseProcLoadavg(raw string) (*LoadAverage, error) {
	fields := strings.Fields(raw)
	if len(fields) < 3 {
		return nil, fmt.Errorf("unexpected /proc/loadavg format")
	}
	l1, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return nil, fmt.Errorf("parse load1: %w", err)
	}
	l5, err := strconv.ParseFloat(fields[1], 64)
	if err != nil {
		return nil, fmt.Errorf("parse load5: %w", err)
	}
	l15, err := strconv.ParseFloat(fields[2], 64)
	if err != nil {
		return nil, fmt.Errorf("parse load15: %w", err)
	}
	return &LoadAverage{
		Load1:  roundTwoDecimals(l1),
		Load5:  roundTwoDecimals(l5),
		Load15: roundTwoDecimals(l15),
	}, nil
}

// parseProcUptime 解析 Linux /proc/uptime 第一列秒数。
func parseProcUptime(raw string) (uint64, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return 0, fmt.Errorf("empty /proc/uptime")
	}
	secs, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || secs < 0 {
		return 0, fmt.Errorf("parse /proc/uptime: %w", err)
	}
	return uint64(secs), nil
}

// computeWindowsCPUPercent 根据两次 GetSystemTimes 的差值计算 CPU 使用率。
// Win32 GetSystemTimes 返回的 kernel 时间已包含 idle 时间，因此总时间为 kernel + user，
// 忙碌时间为 (kernel + user) - idle。
func computeWindowsCPUPercent(idle1, kernel1, user1, idle2, kernel2, user2 uint64) float64 {
	if kernel2 < kernel1 || user2 < user1 || idle2 < idle1 {
		return 0
	}
	kernelDelta := kernel2 - kernel1
	userDelta := user2 - user1
	idleDelta := idle2 - idle1
	totalDelta := kernelDelta + userDelta
	if totalDelta == 0 || idleDelta >= totalDelta {
		return 0
	}
	busyDelta := totalDelta - idleDelta
	return roundPercent((float64(busyDelta) / float64(totalDelta)) * 100)
}

// normalizeWindowsSystemDrive 将 SystemDrive 规范为带反斜杠的根路径（例如 C:\）。
func normalizeWindowsSystemDrive(systemDrive string) string {
	drive := strings.TrimSpace(systemDrive)
	if drive == "" {
		return `C:\`
	}
	if !strings.HasSuffix(drive, `\`) && !strings.HasSuffix(drive, "/") {
		drive += `\`
	}
	return drive
}

// parseDarwinLoadavg 解析 macOS sysctl vm.loadavg 原始结构体：
// struct loadavg { uint32 ldavg[3]; uint32 _pad; uint64 fscale; }（64 位 Darwin 上为 24 字节）。
func parseDarwinLoadavg(raw []byte) (*LoadAverage, error) {
	if len(raw) < 24 {
		return nil, fmt.Errorf("unexpected vm.loadavg length: %d", len(raw))
	}
	l1 := binary.LittleEndian.Uint32(raw[0:4])
	l5 := binary.LittleEndian.Uint32(raw[4:8])
	l15 := binary.LittleEndian.Uint32(raw[8:12])
	fscale := binary.LittleEndian.Uint64(raw[16:24])
	if fscale == 0 {
		return nil, fmt.Errorf("invalid vm.loadavg fscale=0")
	}
	scale := float64(fscale)
	return &LoadAverage{
		Load1:  roundTwoDecimals(float64(l1) / scale),
		Load5:  roundTwoDecimals(float64(l5) / scale),
		Load15: roundTwoDecimals(float64(l15) / scale),
	}, nil
}

// parseDarwinVMStat 解析 macOS /usr/bin/vm_stat 输出，按活动监视器口径将
// active + wired + compressor 计为已用内存，避免把可随时回收的文件缓存算作占用。
func parseDarwinVMStat(raw string, totalBytes uint64) (MemoryStats, error) {
	if totalBytes == 0 {
		return MemoryStats{}, fmt.Errorf("invalid total memory 0")
	}
	var pageSize uint64 = 4096
	var active, wired, compressed uint64
	var sawMetrics bool

	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.Contains(line, "page size of ") {
			idx := strings.Index(line, "page size of ")
			rest := line[idx+len("page size of "):]
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				if parsed, err := strconv.ParseUint(fields[0], 10, 64); err == nil && parsed > 0 {
					pageSize = parsed
				}
			}
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		valText := strings.TrimRight(strings.TrimSpace(line[colon+1:]), ".")
		switch key {
		case "Pages active":
			v, err := strconv.ParseUint(valText, 10, 64)
			if err != nil {
				return MemoryStats{}, fmt.Errorf("parse vm_stat active: %w", err)
			}
			active = v
			sawMetrics = true
		case "Pages wired down":
			v, err := strconv.ParseUint(valText, 10, 64)
			if err != nil {
				return MemoryStats{}, fmt.Errorf("parse vm_stat wired: %w", err)
			}
			wired = v
			sawMetrics = true
		case "Pages occupied by compressor":
			v, err := strconv.ParseUint(valText, 10, 64)
			if err != nil {
				return MemoryStats{}, fmt.Errorf("parse vm_stat compressor: %w", err)
			}
			compressed = v
			sawMetrics = true
		}
	}
	if !sawMetrics {
		return MemoryStats{}, fmt.Errorf("vm_stat output missing memory page counters")
	}

	used := (active + wired + compressed) * pageSize
	if used > totalBytes {
		used = totalBytes
	}
	return MemoryStats{
		UsedBytes:   used,
		TotalBytes:  totalBytes,
		UsedPercent: calcPercent(used, totalBytes),
	}, nil
}

// parseDarwinIOStatCPU 解析 macOS `/usr/sbin/iostat -n 0 -c 2 -w 1` 输出。
// 第一行数据是开机以来的平均值，最后一行数据才是最近采样窗口内的实时 CPU 占比（us sy id）。
func parseDarwinIOStatCPU(raw string) (float64, error) {
	var dataLines [][]string
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		if _, err := strconv.ParseFloat(fields[0], 64); err != nil {
			continue
		}
		if _, err := strconv.ParseFloat(fields[1], 64); err != nil {
			continue
		}
		if _, err := strconv.ParseFloat(fields[2], 64); err != nil {
			continue
		}
		dataLines = append(dataLines, fields)
	}
	if len(dataLines) == 0 {
		return 0, fmt.Errorf("iostat output missing cpu sample")
	}
	latest := dataLines[len(dataLines)-1]
	idle, err := strconv.ParseFloat(latest[2], 64)
	if err != nil {
		return 0, fmt.Errorf("parse iostat idle: %w", err)
	}
	return roundPercent(100 - idle), nil
}
