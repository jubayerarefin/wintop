package metrics

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/net"
	"github.com/shirou/gopsutil/v4/process"
)

// ProcessInfo holds snapshot data for a running process.
type ProcessInfo struct {
	PID        int32
	Name       string
	CPUPercent float64
	MemPercent float32
	MemRSS     uint64 // bytes
	NumThreads int32
}

// DiskInfo holds disk drive stats.
type DiskInfo struct {
	Mountpoint  string
	Fstype      string
	Total       uint64
	Used        uint64
	Free        uint64
	UsedPercent float64
}

// SystemSnapshot contains a point-in-time snapshot of the system.
type SystemSnapshot struct {
	Uptime           uint64
	Hostname         string
	OSName           string
	CPUName          string
	CPUCores         int // Physical cores (e.g. 8)
	CPUPhysicalCores int // Physical cores (e.g. 8)
	CPULogicalCores  int // Logical cores / threads (e.g. 16)
	CPUTotalPct      float64
	CPUCoresPct      []float64
	CPUPowerWatts    float64
	CPUFanRPM        uint32

	MemTotal       uint64
	MemUsed        uint64
	MemAvailable   uint64
	MemUsedPercent float64

	SwapTotal       uint64
	SwapUsed        uint64
	SwapUsedPercent float64

	Disks []DiskInfo

	NetBytesRecvPerSec float64
	NetBytesSentPerSec float64
	NetTotalRecv       uint64
	NetTotalSent       uint64

	GPUs []GPUInfo

	Processes []ProcessInfo
}

// Collector continuously monitors system metrics and provides snapshots.
type Collector struct {
	mu           sync.RWMutex
	snapshot     SystemSnapshot
	cpuHistory   []float64
	netRecvHist  []float64
	netSentHist  []float64
	gpuHistory   []float64
	historyLimit int

	cpuPower *CPUPowerCollector

	// Static identity data, queried once at startup.
	cpuName          string
	cpuPhysicalCores int
	cpuLogicalCores  int
	hostname         string
	osName           string

	procNameCache     map[int32]procIdentity
	procNameCacheTick int

	diskPartitions   []disk.PartitionStat
	lastDiskScan     time.Time
	disksRefreshTime time.Duration

	prevNetTime time.Time
	prevNetRecv uint64
	prevNetSent uint64

	stopChan   chan struct{}
	stopOnce   sync.Once
	lastFanTry time.Time
	cachedFan  uint32
}

// disksRefreshInterval is how often the (slow, rarely-changing) disk
// partition list is re-enumerated. Usage stats are still sampled per tick.
const disksRefreshInterval = 60 * time.Second

// fanRetryInterval caps how often a failed fan-RPM WMI probe is retried.
const fanRetryInterval = 60 * time.Second

// procIdentity holds slow-changing per-process fields cached across ticks.
type procIdentity struct {
	name       string
	numThreads int32
}

// NewCollector creates a collector with specified history length.
func NewCollector(historyLimit int) *Collector {
	if historyLimit < 30 {
		historyLimit = 120
	}
	return &Collector{
		historyLimit:     historyLimit,
		cpuHistory:       make([]float64, 0, historyLimit),
		netRecvHist:      make([]float64, 0, historyLimit),
		netSentHist:      make([]float64, 0, historyLimit),
		gpuHistory:       make([]float64, 0, historyLimit),
		cpuPower:         NewCPUPowerCollector(),
		stopChan:         make(chan struct{}),
		procNameCache:    make(map[int32]procIdentity),
		disksRefreshTime: disksRefreshInterval,
	}
}

// Start launches the polling loop at the specified interval.
func (c *Collector) Start(interval time.Duration) {
	// Query static identity data once; it never changes during runtime.
	if hInfo, err := host.Info(); err == nil {
		c.hostname = hInfo.Hostname
		c.osName = fmt.Sprintf("%s %s", hInfo.Platform, hInfo.PlatformVersion)
	}
	if cInfos, err := cpu.Info(); err == nil && len(cInfos) > 0 {
		c.cpuName = cInfos[0].ModelName
	}
	if physical, err := cpu.Counts(false); err == nil && physical > 0 {
		c.cpuPhysicalCores = physical
	}
	if logical, err := cpu.Counts(true); err == nil && logical > 0 {
		c.cpuLogicalCores = logical
	}
	// Probe the fan sensor once up front; QueryCPUFanRPM caches the result
	// and rate-limits retries internally.
	c.cachedFan = QueryCPUFanRPM()

	// First immediate collection
	c.collect()

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-c.stopChan:
				return
			case <-ticker.C:
				c.collect()
			}
		}
	}()
}

// Stop terminates the polling goroutine. Safe to call multiple times and
// from multiple goroutines (the UI quit path and main's deferred call can
// both reach it).
func (c *Collector) Stop() {
	c.stopOnce.Do(func() {
		close(c.stopChan)
		if c.cpuPower != nil {
			c.cpuPower.Close()
		}
	})
}

// GetSnapshot returns a copy of the current snapshot and history.
func (c *Collector) GetSnapshot() (SystemSnapshot, []float64, []float64, []float64, []float64) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	cpuCopy := make([]float64, len(c.cpuHistory))
	copy(cpuCopy, c.cpuHistory)

	netRecvCopy := make([]float64, len(c.netRecvHist))
	copy(netRecvCopy, c.netRecvHist)

	netSentCopy := make([]float64, len(c.netSentHist))
	copy(netSentCopy, c.netSentHist)

	gpuCopy := make([]float64, len(c.gpuHistory))
	copy(gpuCopy, c.gpuHistory)

	return c.snapshot, cpuCopy, netRecvCopy, netSentCopy, gpuCopy
}

func (c *Collector) collect() {
	var snap SystemSnapshot

	// Host info: only uptime is dynamic; the rest is static and was
	// queried once at startup.
	if hInfo, err := host.Info(); err == nil {
		snap.Uptime = hInfo.Uptime
	}
	snap.Hostname = c.hostname
	snap.OSName = c.osName

	// CPU info & core counts were queried once at startup (see Start).
	snap.CPUName = c.cpuName
	snap.CPUPhysicalCores = c.cpuPhysicalCores
	snap.CPULogicalCores = c.cpuLogicalCores

	// CPU Percentages (per-core; total derived as the mean to avoid a second
	// full CPU sampling pass per tick).
	if corePcts, err := cpu.Percent(0, true); err == nil {
		snap.CPUCoresPct = corePcts
		if len(corePcts) > 0 {
			var sum float64
			for _, p := range corePcts {
				sum += p
			}
			snap.CPUTotalPct = sum / float64(len(corePcts))
			if snap.CPULogicalCores == 0 {
				snap.CPULogicalCores = len(corePcts)
			}
		}
	}

	if snap.CPUPhysicalCores == 0 {
		snap.CPUPhysicalCores = snap.CPULogicalCores
	}
	snap.CPUCores = snap.CPUPhysicalCores

	// CPU Power & Fan RPM
	if c.cpuPower != nil {
		snap.CPUPowerWatts = c.cpuPower.QueryPower()
	}
	snap.CPUFanRPM = c.fanRPM()

	// Memory & Swap
	if vMem, err := mem.VirtualMemory(); err == nil {
		snap.MemTotal = vMem.Total
		snap.MemUsed = vMem.Used
		snap.MemAvailable = vMem.Available
		snap.MemUsedPercent = vMem.UsedPercent
	}
	if sMem, err := mem.SwapMemory(); err == nil {
		snap.SwapTotal = sMem.Total
		snap.SwapUsed = sMem.Used
		snap.SwapUsedPercent = sMem.UsedPercent
	}

	// Disks: enumeration is slow and rarely changes; cache the partition
	// list and refresh it every 60s. Usage stats stay per-tick.
	if c.lastDiskScan.IsZero() || time.Since(c.lastDiskScan) >= c.disksRefreshTime {
		if parts, err := disk.Partitions(false); err == nil {
			c.diskPartitions = parts[:0:0]
			for _, p := range parts {
				if strings.HasPrefix(p.Device, "CD-ROM") {
					continue
				}
				c.diskPartitions = append(c.diskPartitions, p)
			}
		}
		c.lastDiskScan = time.Now()
	}
	for _, p := range c.diskPartitions {
		if u, err := disk.Usage(p.Mountpoint); err == nil && u.Total > 0 {
			snap.Disks = append(snap.Disks, DiskInfo{
				Mountpoint:  p.Mountpoint,
				Fstype:      p.Fstype,
				Total:       u.Total,
				Used:        u.Used,
				Free:        u.Free,
				UsedPercent: u.UsedPercent,
			})
		}
	}

	// Network
	now := time.Now()
	if netCounters, err := net.IOCounters(false); err == nil && len(netCounters) > 0 {
		currentRecv := netCounters[0].BytesRecv
		currentSent := netCounters[0].BytesSent
		snap.NetTotalRecv = currentRecv
		snap.NetTotalSent = currentSent

		if !c.prevNetTime.IsZero() {
			dt := now.Sub(c.prevNetTime).Seconds()
			if dt > 0 {
				if currentRecv >= c.prevNetRecv {
					snap.NetBytesRecvPerSec = float64(currentRecv-c.prevNetRecv) / dt
				}
				if currentSent >= c.prevNetSent {
					snap.NetBytesSentPerSec = float64(currentSent-c.prevNetSent) / dt
				}
			}
		}
		c.prevNetTime = now
		c.prevNetRecv = currentRecv
		c.prevNetSent = currentSent
	}

	// GPUs
	snap.GPUs = collectGPUs()

	// Processes
	snap.Processes = c.collectProcesses()

	// Update collector state
	c.mu.Lock()
	c.snapshot = snap

	c.cpuHistory = appendInPlace(c.cpuHistory, snap.CPUTotalPct, c.historyLimit)

	c.netRecvHist = appendInPlace(c.netRecvHist, snap.NetBytesRecvPerSec, c.historyLimit)

	c.netSentHist = appendInPlace(c.netSentHist, snap.NetBytesSentPerSec, c.historyLimit)

	var gpuPct float64
	if len(snap.GPUs) > 0 {
		gpuPct = snap.GPUs[0].UtilizationGPU
	}
	c.gpuHistory = appendInPlace(c.gpuHistory, gpuPct, c.historyLimit)
	c.mu.Unlock()
}

// appendInPlace appends v to h, dropping the oldest entry when the
// historyLimit is exceeded. It shifts in place instead of re-slicing so the
// underlying array (and its capacity) is reused across ticks.
func appendInPlace(h []float64, v float64, limit int) []float64 {
	if len(h) < cap(h) {
		h = append(h, v)
	} else {
		copy(h, h[1:])
		h[len(h)-1] = v
	}
	if len(h) > limit {
		h = h[:limit]
	}
	return h
}

// fanRPM returns the cached CPU fan speed. The underlying WMI probe is
// expensive, so it runs at most once at startup and is retried at most every
// fanRetryInterval when it yielded no reading.
func (c *Collector) fanRPM() uint32 {
	if c.cachedFan > 0 {
		return c.cachedFan
	}
	if !c.lastFanTry.IsZero() && time.Since(c.lastFanTry) < fanRetryInterval {
		return 0
	}
	c.lastFanTry = time.Now()
	c.cachedFan = QueryCPUFanRPM()
	return c.cachedFan
}

// procIdentityRefreshEvery is how many ticks pass before a process's
// slow-changing identity fields (name, thread count) are re-queried.
const procIdentityRefreshEvery = 3

func (c *Collector) collectProcesses() []ProcessInfo {
	procs, err := process.Processes()
	if err != nil {
		return nil
	}

	// MemTotal is needed to derive per-process memory percentage locally;
	// reading it once here avoids a system-wide memory query per process
	// (gopsutil's MemoryPercent re-reads it on every call).
	var memTotal uint64
	if vMem, err := mem.VirtualMemory(); err == nil {
		memTotal = vMem.Total
	}

	c.procNameCacheTick++
	refreshIdentities := c.procNameCacheTick%procIdentityRefreshEvery == 0

	live := make(map[int32]struct{}, len(procs))
	var res []ProcessInfo
	for _, p := range procs {
		live[p.Pid] = struct{}{}

		var ident procIdentity
		if cached, ok := c.procNameCache[p.Pid]; ok && !refreshIdentities {
			ident = cached
		} else {
			name, err := p.Name()
			if err != nil || name == "" {
				continue
			}
			threads, _ := p.NumThreads()
			ident = procIdentity{name: name, numThreads: threads}
			c.procNameCache[p.Pid] = ident
		}

		cpuPct, _ := p.CPUPercent()

		// Single memory read per process: derive the percentage from RSS
		// against the MemTotal fetched above instead of calling
		// MemoryPercent() (which fetches RSS a second time).
		var rss uint64
		var memPct float32
		if memInfo, err := p.MemoryInfo(); err == nil && memInfo != nil {
			rss = memInfo.RSS
			if memTotal > 0 {
				memPct = float32(float64(rss) / float64(memTotal) * 100)
			}
		}

		res = append(res, ProcessInfo{
			PID:        p.Pid,
			Name:       ident.name,
			CPUPercent: cpuPct,
			MemPercent: memPct,
			MemRSS:     rss,
			NumThreads: ident.numThreads,
		})
	}

	// Drop cached identities for processes that exited.
	if refreshIdentities {
		for pid := range c.procNameCache {
			if _, ok := live[pid]; !ok {
				delete(c.procNameCache, pid)
			}
		}
	}

	sort.Slice(res, func(i, j int) bool {
		return res[i].CPUPercent > res[j].CPUPercent
	})

	return res
}
