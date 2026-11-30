package health

import (
	"context"
	"encoding/binary"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCollectorCacheTTLAndExpiration(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	currentTime := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var calls atomic.Int32
	collector := newCollector(10*time.Second, time.Second, currentTime, func(ctx context.Context) (Snapshot, error) {
		n := calls.Add(1)
		return Snapshot{
			OS:            "linux",
			CPUPercent:    float64(n) * 12.34,
			Memory:        MemoryStats{UsedBytes: 2 << 30, TotalBytes: 8 << 30},
			Disk:          DiskStats{Path: "/", UsedBytes: 20 << 30, TotalBytes: 100 << 30},
			Load:          &LoadAverage{Load1: 0.456, Load5: 0.321, Load15: 0.199},
			UptimeSeconds: 3600,
		}, nil
	})

	first, err := collector.Snapshot(context.Background(), false)
	if err != nil {
		t.Fatalf("first snapshot failed: %v", err)
	}
	if first.Cached {
		t.Fatal("first snapshot should not be marked cached")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	if first.CPUPercent != 12.3 || first.Memory.UsedPercent != 25 || first.Disk.UsedPercent != 20 {
		t.Fatalf("unexpected normalized metrics: %+v", first)
	}
	if first.Load == nil || first.Load.Load1 != 0.46 || first.Load.Load5 != 0.32 || first.Load.Load15 != 0.2 {
		t.Fatalf("unexpected load average: %+v", first.Load)
	}

	// 校验缓存深拷贝：修改调用方拿到的指针字段，不能污染内部缓存。
	first.Load.Load1 = 99.9

	advance(9 * time.Second)
	second, err := collector.Snapshot(context.Background(), false)
	if err != nil {
		t.Fatalf("cached snapshot failed: %v", err)
	}
	if !second.Cached {
		t.Fatal("snapshot within 10s TTL should hit cache")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (cache hit)", calls.Load())
	}
	if second.Load == nil || second.Load.Load1 != 0.46 {
		t.Fatalf("cached load mutated: %+v", second.Load)
	}
	if !second.CollectedAt.Equal(first.CollectedAt) {
		t.Fatalf("cached collected_at = %v, want %v", second.CollectedAt, first.CollectedAt)
	}

	// 满 10s 后缓存过期，触发第二次真实采样。
	advance(1 * time.Second)
	third, err := collector.Snapshot(context.Background(), false)
	if err != nil {
		t.Fatalf("expired snapshot failed: %v", err)
	}
	if third.Cached {
		t.Fatal("snapshot after TTL expiration should not be cached")
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
	if third.CPUPercent != 24.7 {
		t.Fatalf("third cpu = %v, want 24.7", third.CPUPercent)
	}
}

func TestCollectorForceBypassesAndRefreshesCache(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	collector := newCollector(10*time.Second, time.Second, func() time.Time { return now }, func(ctx context.Context) (Snapshot, error) {
		n := calls.Add(1)
		return Snapshot{
			OS:         "windows",
			CPUPercent: float64(n * 10),
			Memory:     MemoryStats{UsedBytes: 1 << 30, TotalBytes: 4 << 30},
			Disk:       DiskStats{Path: `C:\`, UsedBytes: 50 << 30, TotalBytes: 100 << 30},
		}, nil
	})

	first, err := collector.Snapshot(context.Background(), false)
	if err != nil {
		t.Fatalf("first snapshot failed: %v", err)
	}
	if first.CPUPercent != 10 || first.Cached {
		t.Fatalf("unexpected first snapshot: %+v", first)
	}

	now = now.Add(2 * time.Second)
	forced, err := collector.Snapshot(context.Background(), true)
	if err != nil {
		t.Fatalf("forced snapshot failed: %v", err)
	}
	if forced.Cached {
		t.Fatal("forced snapshot must report cached=false")
	}
	if forced.CPUPercent != 20 || calls.Load() != 2 {
		t.Fatalf("forced snapshot = %+v, calls = %d", forced, calls.Load())
	}

	// force=true 成功后应刷新缓存，后续普通请求直接命中新值。
	now = now.Add(2 * time.Second)
	cached, err := collector.Snapshot(context.Background(), false)
	if err != nil {
		t.Fatalf("subsequent cached snapshot failed: %v", err)
	}
	if !cached.Cached || cached.CPUPercent != 20 || calls.Load() != 2 {
		t.Fatalf("cached snapshot = %+v, calls = %d", cached, calls.Load())
	}
}

func TestCollectorSingleflightCoalescesConcurrentSamples(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	collector := newCollector(10*time.Second, time.Second, time.Now, func(ctx context.Context) (Snapshot, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return Snapshot{
			OS:         "linux",
			CPUPercent: 42.5,
			Memory:     MemoryStats{UsedBytes: 4 << 30, TotalBytes: 8 << 30},
			Disk:       DiskStats{Path: "/", UsedBytes: 10 << 30, TotalBytes: 20 << 30},
		}, nil
	})

	const workers = 16
	results := make([]Snapshot, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		force := i%2 == 0
		go func(idx int, f bool) {
			defer wg.Done()
			results[idx], errs[idx] = collector.Snapshot(context.Background(), f)
		}(i, force)
	}

	<-started
	// 留一点窗口让其余并发协程全部进入 singleflight。
	time.Sleep(30 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent sample calls = %d, want 1", got)
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if results[i].CPUPercent != 42.5 {
			t.Fatalf("worker %d cpu = %v, want 42.5", i, results[i].CPUPercent)
		}
	}
}

func TestCollectorCallerCancelDoesNotAbortSharedSingleflight(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	collector := newCollector(10*time.Second, time.Second, time.Now, func(ctx context.Context) (Snapshot, error) {
		close(started)
		select {
		case <-release:
			return Snapshot{OS: "linux", CPUPercent: 33.3}, nil
		case <-ctx.Done():
			return Snapshot{}, ctx.Err()
		}
	})

	shortCtx, cancelShort := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancelShort()

	errA := make(chan error, 1)
	resB := make(chan Snapshot, 1)
	errB := make(chan error, 1)

	go func() {
		_, err := collector.Snapshot(shortCtx, false)
		errA <- err
	}()

	<-started
	go func() {
		snap, err := collector.Snapshot(context.Background(), false)
		resB <- snap
		errB <- err
	}()

	if err := <-errA; !errors.Is(err, ErrTimeout) {
		t.Fatalf("short caller error = %v, want ErrTimeout", err)
	}
	close(release)
	if err := <-errB; err != nil {
		t.Fatalf("second caller should still succeed, got err: %v", err)
	}
	if snap := <-resB; snap.CPUPercent != 33.3 {
		t.Fatalf("second caller cpu = %v, want 33.3", snap.CPUPercent)
	}
}

func TestCollectorHardTimeoutAndPreservePreviousCacheOnError(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	var attempt atomic.Int32
	unblockStuck := make(chan struct{})
	defer close(unblockStuck)

	collector := newCollector(10*time.Second, 60*time.Millisecond, func() time.Time { return now }, func(ctx context.Context) (Snapshot, error) {
		switch attempt.Add(1) {
		case 1:
			return Snapshot{OS: "linux", CPUPercent: 15.0}, nil
		case 2:
			// 模拟不响应 context 取消的阻塞系统调用（例如卡死的网络文件系统挂载）。
			<-unblockStuck
			return Snapshot{OS: "linux", CPUPercent: 99.0}, nil
		default:
			return Snapshot{}, errors.New("sensor unavailable")
		}
	})

	first, err := collector.Snapshot(context.Background(), false)
	if err != nil || first.CPUPercent != 15.0 {
		t.Fatalf("initial snapshot failed: snap=%+v err=%v", first, err)
	}

	// force=true 触发超时，必须在硬超时附近立即返回 ErrTimeout。
	start := time.Now()
	_, err = collector.Snapshot(context.Background(), true)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("stuck sample err = %v, want ErrTimeout", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("hard timeout took too long: %v", elapsed)
	}

	// 再次强制刷新遇到普通采样失败，也不得破坏之前仍在 TTL 内的有效缓存。
	if _, err := collector.Snapshot(context.Background(), true); err == nil {
		t.Fatal("expected error from failing sample")
	}
	now = now.Add(3 * time.Second)
	fallbackCache, err := collector.Snapshot(context.Background(), false)
	if err != nil {
		t.Fatalf("previous valid cache should remain intact, got err: %v", err)
	}
	if !fallbackCache.Cached || fallbackCache.CPUPercent != 15.0 {
		t.Fatalf("unexpected cached snapshot after errors: %+v", fallbackCache)
	}
}

func TestPlatformParsers(t *testing.T) {
	t.Run("linux proc parsers", func(t *testing.T) {
		before, err := parseProcStatCPU("cpu  100 0 50 800 50 0 0 0 0 0\ncpu0 50 0 25 400 25 0 0 0 0 0\n")
		if err != nil {
			t.Fatalf("parse before /proc/stat: %v", err)
		}
		after, err := parseProcStatCPU("cpu  160 10 80 840 60 0 0 0 0 0\n")
		if err != nil {
			t.Fatalf("parse after /proc/stat: %v", err)
		}
		// totalDelta = 150, idleDelta = (840+60)-(800+50) = 50, busy = 100 -> 66.7%
		if got := computeCPUPercent(before, after); got != 66.7 {
			t.Fatalf("linux cpu = %v, want 66.7", got)
		}

		mem, err := parseProcMeminfo("MemTotal:        8000000 kB\nMemFree:         1000000 kB\nMemAvailable:    2000000 kB\n")
		if err != nil {
			t.Fatalf("parse /proc/meminfo: %v", err)
		}
		if mem.TotalBytes != 8000000*1024 || mem.UsedBytes != 6000000*1024 || mem.UsedPercent != 75 {
			t.Fatalf("unexpected linux mem: %+v", mem)
		}

		// 旧内核缺少 MemAvailable 时的回退逻辑
		memFallback, err := parseProcMeminfo("MemTotal: 4000 kB\nMemFree: 500 kB\nBuffers: 500 kB\nCached: 1000 kB\n")
		if err != nil {
			t.Fatalf("parse fallback /proc/meminfo: %v", err)
		}
		if memFallback.UsedPercent != 50 {
			t.Fatalf("fallback mem percent = %v, want 50", memFallback.UsedPercent)
		}

		load, err := parseProcLoadavg("0.42 1.15 2.08 1/312 12345\n")
		if err != nil {
			t.Fatalf("parse /proc/loadavg: %v", err)
		}
		if load.Load1 != 0.42 || load.Load5 != 1.15 || load.Load15 != 2.08 {
			t.Fatalf("unexpected linux load: %+v", load)
		}

		uptime, err := parseProcUptime("86412.79 172000.11\n")
		if err != nil {
			t.Fatalf("parse /proc/uptime: %v", err)
		}
		if uptime != 86412 {
			t.Fatalf("uptime = %d, want 86412", uptime)
		}
	})

	t.Run("windows cpu and drive helpers", func(t *testing.T) {
		// kernelDelta = 100 (包含 idleDelta = 60), userDelta = 100 -> total=200, busy=140 -> 70%
		if got := computeWindowsCPUPercent(1000, 2000, 500, 1060, 2100, 600); got != 70 {
			t.Fatalf("windows cpu = %v, want 70", got)
		}
		if got := normalizeWindowsSystemDrive("D:"); got != `D:\` {
			t.Fatalf("drive = %q, want D:\\", got)
		}
		if got := normalizeWindowsSystemDrive(""); got != `C:\` {
			t.Fatalf("empty drive = %q, want C:\\", got)
		}
	})

	t.Run("darwin parsers", func(t *testing.T) {
		rawLoad := make([]byte, 24)
		binary.LittleEndian.PutUint32(rawLoad[0:4], 3072)  // 1.50 * 2048
		binary.LittleEndian.PutUint32(rawLoad[4:8], 2560)  // 1.25 * 2048
		binary.LittleEndian.PutUint32(rawLoad[8:12], 1536) // 0.75 * 2048
		binary.LittleEndian.PutUint64(rawLoad[16:24], 2048)
		load, err := parseDarwinLoadavg(rawLoad)
		if err != nil {
			t.Fatalf("parse vm.loadavg: %v", err)
		}
		if load.Load1 != 1.5 || load.Load5 != 1.25 || load.Load15 != 0.75 {
			t.Fatalf("unexpected darwin load: %+v", load)
		}

		vmStatSample := `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                                   165875.
Pages active:                                 187572.
Pages inactive:                               192651.
Pages wired down:                             136670.
Pages occupied by compressor:                 326076.
`
		const total16G = 16 * 1024 * 1024 * 1024
		mem, err := parseDarwinVMStat(vmStatSample, total16G)
		if err != nil {
			t.Fatalf("parse vm_stat: %v", err)
		}
		wantUsed := uint64(187572+136670+326076) * 16384
		if mem.UsedBytes != wantUsed || mem.TotalBytes != total16G {
			t.Fatalf("unexpected darwin mem: %+v, want used=%d", mem, wantUsed)
		}

		iostatSample := `      cpu    load average
 us sy id   1m   5m   15m
 10  4 86  1.50 1.43 1.46
  6  3 91  1.50 1.43 1.46
`
		cpu, err := parseDarwinIOStatCPU(iostatSample)
		if err != nil {
			t.Fatalf("parse iostat: %v", err)
		}
		if cpu != 9 {
			t.Fatalf("darwin cpu = %v, want 9", cpu)
		}
	})
}

func TestCollectorLiveHostSmoke(t *testing.T) {
	collector := NewCollector()
	snap, err := collector.Snapshot(context.Background(), false)
	if err != nil {
		t.Fatalf("live snapshot failed: %v", err)
	}
	if snap.OS != runtime.GOOS {
		t.Fatalf("os = %q, want %q", snap.OS, runtime.GOOS)
	}
	if snap.Cached {
		t.Fatal("first live snapshot must not be cached")
	}
	if snap.CPUPercent < 0 || snap.CPUPercent > 100 {
		t.Fatalf("cpu out of range: %v", snap.CPUPercent)
	}
	if snap.Memory.TotalBytes == 0 || snap.Memory.UsedBytes > snap.Memory.TotalBytes {
		t.Fatalf("invalid live memory stats: %+v", snap.Memory)
	}
	if snap.Disk.Path == "" || snap.Disk.TotalBytes == 0 || snap.Disk.UsedBytes > snap.Disk.TotalBytes {
		t.Fatalf("invalid live disk stats: %+v", snap.Disk)
	}
	if snap.UptimeSeconds == 0 {
		t.Fatalf("expected positive uptime, got %d", snap.UptimeSeconds)
	}
	if snap.CollectedAt.IsZero() {
		t.Fatal("collected_at should be set")
	}
	if runtime.GOOS == "windows" && snap.Load != nil {
		t.Fatalf("windows should omit load average, got %+v", snap.Load)
	}
	if (runtime.GOOS == "linux" || runtime.GOOS == "darwin") && snap.Load == nil {
		t.Fatal("unix host should report load average")
	}

	cached, err := collector.Snapshot(context.Background(), false)
	if err != nil {
		t.Fatalf("cached live snapshot failed: %v", err)
	}
	if !cached.Cached {
		t.Fatal("immediate second call should hit 10s cache")
	}
}
