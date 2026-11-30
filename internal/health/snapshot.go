package health

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// DefaultCacheTTL 是节点本地健康快照的内存缓存有效期。
	DefaultCacheTTL = 10 * time.Second
	// DefaultSampleTimeout 是单次真实采样的硬超时上限，防止系统 API 或异常挂载阻塞长连接。
	DefaultSampleTimeout = 2 * time.Second
	// DefaultCPUWindow 是 CPU 使用率两次采样之间的观测窗口。
	DefaultCPUWindow = 200 * time.Millisecond
)

// ErrTimeout 表示节点健康快照采样超过硬超时上限或调用方已超时。
var ErrTimeout = errors.New("health snapshot timed out")

// Snapshot 表示一次节点按需健康快照的最小监控视图。
// 字段保持克制，只服务设备健康一眼总览，不携带历史序列或流量统计。
type Snapshot struct {
	OS            string       `json:"os"`
	CPUPercent    float64      `json:"cpu_percent"`
	Memory        MemoryStats  `json:"memory"`
	Disk          DiskStats    `json:"disk"`
	Load          *LoadAverage `json:"load,omitempty"`
	UptimeSeconds uint64       `json:"uptime_seconds"`
	CollectedAt   time.Time    `json:"collected_at"`
	Cached        bool         `json:"cached"`
}

// MemoryStats 描述宿主机物理内存占用。
type MemoryStats struct {
	UsedBytes   uint64  `json:"used_bytes"`
	TotalBytes  uint64  `json:"total_bytes"`
	UsedPercent float64 `json:"used_percent"`
}

// DiskStats 描述主分区（Linux 根分区、macOS 数据卷或根分区、Windows 系统盘）的磁盘占用。
type DiskStats struct {
	Path        string  `json:"path"`
	UsedBytes   uint64  `json:"used_bytes"`
	TotalBytes  uint64  `json:"total_bytes"`
	UsedPercent float64 `json:"used_percent"`
}

// LoadAverage 描述类 Unix 系统的 1m / 5m / 15m 平均负载；Windows 节点省略该字段。
type LoadAverage struct {
	Load1  float64 `json:"load1"`
	Load5  float64 `json:"load5"`
	Load15 float64 `json:"load15"`
}

type sampleFunc func(context.Context) (Snapshot, error)

// Collector 维护纯内存的按需健康快照缓存。
// 正常请求在 10s TTL 内直接命中缓存；缓存过期或 force=true 时通过 singleflight
// 合并并发采样，避免多端同时刷新造成重复系统调用击穿。
type Collector struct {
	ttl           time.Duration
	sampleTimeout time.Duration
	now           func() time.Time
	sample        sampleFunc

	mu       sync.RWMutex
	cached   Snapshot
	hasCache bool
	group    singleflight.Group
}

// NewCollector 创建默认配置的节点健康采集器（10s TTL + 2s 硬超时）。
func NewCollector() *Collector {
	return newCollector(DefaultCacheTTL, DefaultSampleTimeout, time.Now, collectSystemSnapshot)
}

func newCollector(ttl, sampleTimeout time.Duration, now func() time.Time, sample sampleFunc) *Collector {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	if sampleTimeout <= 0 {
		sampleTimeout = DefaultSampleTimeout
	}
	if now == nil {
		now = time.Now
	}
	if sample == nil {
		sample = collectSystemSnapshot
	}
	return &Collector{
		ttl:           ttl,
		sampleTimeout: sampleTimeout,
		now:           now,
		sample:        sample,
	}
}

// Snapshot 按需获取节点健康快照。
// 当 force 为 false 且内存缓存未超过 TTL 时直接返回缓存副本；
// 否则触发一次受 2s 硬超时保护的真实采样，并与同批次并发请求共享结果。
func (c *Collector) Snapshot(ctx context.Context, force bool) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, normalizeContextError(err)
	}

	if !force {
		if snap, ok := c.readFreshCache(); ok {
			return snap, nil
		}
	}

	// 使用 DoChan 配合外层 select，既保证多个并发请求合并为一次真实采样，
	// 又避免某个调用方提前取消 context 时误杀仍在等待结果的同批次调用方。
	resultCh := c.group.DoChan("collect", func() (any, error) {
		snap, err := c.runSampleWithTimeout()
		if err != nil {
			return Snapshot{}, err
		}
		c.storeCache(snap)
		return snap, nil
	})

	select {
	case <-ctx.Done():
		return Snapshot{}, normalizeContextError(ctx.Err())
	case res := <-resultCh:
		if res.Err != nil {
			return Snapshot{}, res.Err
		}
		snap := cloneSnapshot(res.Val.(Snapshot))
		snap.Cached = false
		return snap, nil
	}
}

func (c *Collector) readFreshCache() (Snapshot, bool) {
	now := c.now()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.hasCache {
		return Snapshot{}, false
	}
	age := now.Sub(c.cached.CollectedAt)
	if age < 0 || age >= c.ttl {
		return Snapshot{}, false
	}
	snap := cloneSnapshot(c.cached)
	snap.Cached = true
	return snap, true
}

func (c *Collector) storeCache(snap Snapshot) {
	stored := cloneSnapshot(snap)
	stored.Cached = false
	c.mu.Lock()
	c.cached = stored
	c.hasCache = true
	c.mu.Unlock()
}

func (c *Collector) runSampleWithTimeout() (Snapshot, error) {
	sampleCtx, cancel := context.WithTimeout(context.Background(), c.sampleTimeout)
	defer cancel()

	type sampleOutcome struct {
		snap Snapshot
		err  error
	}
	// 将实际系统调用放入独立 goroutine：即使某些平台 syscall（如异常磁盘挂载上的 statfs）
	// 无法立即响应 context 取消，也能在硬超时到达后立刻返回错误，不拖累调用方和长连接。
	done := make(chan sampleOutcome, 1)
	go func() {
		snap, err := c.sample(sampleCtx)
		done <- sampleOutcome{snap: snap, err: err}
	}()

	select {
	case <-sampleCtx.Done():
		return Snapshot{}, fmt.Errorf("%w: %v", ErrTimeout, sampleCtx.Err())
	case outcome := <-done:
		if outcome.err != nil {
			return Snapshot{}, normalizeContextError(outcome.err)
		}
		return c.normalizeSnapshot(outcome.snap), nil
	}
}

func (c *Collector) normalizeSnapshot(snap Snapshot) Snapshot {
	out := cloneSnapshot(snap)
	if out.OS == "" {
		out.OS = runtime.GOOS
	}
	if out.CollectedAt.IsZero() {
		out.CollectedAt = c.now().UTC().Truncate(time.Second)
	} else {
		out.CollectedAt = out.CollectedAt.UTC().Truncate(time.Second)
	}
	out.CPUPercent = roundPercent(out.CPUPercent)
	out.Memory.UsedPercent = calcPercent(out.Memory.UsedBytes, out.Memory.TotalBytes)
	out.Disk.UsedPercent = calcPercent(out.Disk.UsedBytes, out.Disk.TotalBytes)
	if out.Load != nil {
		out.Load.Load1 = roundTwoDecimals(out.Load.Load1)
		out.Load.Load5 = roundTwoDecimals(out.Load.Load5)
		out.Load.Load15 = roundTwoDecimals(out.Load.Load15)
	}
	out.Cached = false
	return out
}

func cloneSnapshot(snap Snapshot) Snapshot {
	cloned := snap
	if snap.Load != nil {
		loadCopy := *snap.Load
		cloned.Load = &loadCopy
	}
	return cloned
}

func normalizeContextError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", ErrTimeout, err)
	}
	return err
}

func calcPercent(used, total uint64) float64 {
	if total == 0 {
		return 0
	}
	return roundPercent((float64(used) / float64(total)) * 100)
}

func roundPercent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	if v >= 100 {
		return 100
	}
	return math.Round(v*10) / 10
}

func roundTwoDecimals(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return math.Round(v*100) / 100
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
