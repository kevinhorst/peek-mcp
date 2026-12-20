package session

import (
	"context"
	"log/slog"
	"runtime/debug"
	"runtime/metrics"
	"time"
)

const (
	memoryCheckInterval = 2 * time.Second

	// A drop aims at 90% of the limit, so the next few turns do not exceed it again at once.
	shedTargetDivisor = 10
	shedTargetShare   = 9

	metricGcCycles     = "/gc/cycles/total:gc-cycles"
	metricHeapFree     = "/memory/classes/heap/free:bytes"
	metricHeapGoal     = "/gc/heap/goal:bytes"
	metricHeapLive     = "/gc/heap/live:bytes"
	metricHeapObjects  = "/memory/classes/heap/objects:bytes"
	metricHeapReleased = "/memory/classes/heap/released:bytes"
	metricHeapUnused   = "/memory/classes/heap/unused:bytes"
	metricTotal        = "/memory/classes/total:bytes"
)

// MemoryCap keeps the process under a memory limit by dropping buffered turns. It never sets the runtime's own limit: below the live heap that one collects nonstop.
type MemoryCap struct {
	hasWarned      bool
	judgedGcCycles uint64
	limitBytes     uint64
	store          *Store
}

func NewMemoryCap(limitBytes uint64, store *Store) *MemoryCap {
	return &MemoryCap{limitBytes: limitBytes, store: store}
}

// enforce drops turns in one pass and forces at most one collection per collection of the runtime's own, so a limit out of reach never turns into a loop.
func (c *MemoryCap) enforce() {
	usage := readMemoryUsage()
	isJudged := usage.gcCycles == c.judgedGcCycles
	if isJudged {
		return
	}

	c.judgedGcCycles = usage.gcCycles
	var excess, shed uint64
	if usage.projectedBytes > c.limitBytes {
		excess = usage.liveExcess(c.limitBytes / shedTargetDivisor * shedTargetShare)
		shed = c.store.ShedTurns(excess)
	}

	isReleasable := shed > 0 || usage.heldBytes > c.limitBytes
	if isReleasable {
		debug.FreeOSMemory()
		usage = readMemoryUsage()
		c.judgedGcCycles = usage.gcCycles
		slog.Debug("MemoryCap.enforce: Released memory", "dropped_mb", shed>>20, "projected_mb", usage.projectedBytes>>20)
	}
	if shed < excess {
		c.warnUnreachable(usage)
	}
}

// warnUnreachable warns once, after the initial load, that the limit is exceeded with nothing left to drop.
func (c *MemoryCap) warnUnreachable(usage memoryUsage) {
	isSettled := c.store.IsReady() && usage.projectedBytes > c.limitBytes
	if c.hasWarned || !isSettled {
		return
	}

	c.hasWarned = true
	slog.Warn("MemoryCap.warnUnreachable: Limit is below what peek needs without any buffered turns", "limit_mb", c.limitBytes>>20, "needed_mb", usage.projectedBytes>>20)
}

func (c *MemoryCap) Run(ctx context.Context) error {
	ticker := time.NewTicker(memoryCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			c.enforce()
		}
	}
}

type memoryUsage struct {
	gcCycles       uint64
	heapGoalBytes  uint64
	heapLiveBytes  uint64
	heldBytes      uint64 // not yet returned to the operating system
	projectedBytes uint64 // at the next collection: the heap goal plus everything outside the heap
}

// liveExcess is how much live heap has to go for the projection to fall to the target: the heap goal shrinks in proportion to the live heap.
func (u memoryUsage) liveExcess(targetBytes uint64) uint64 {
	if u.projectedBytes <= targetBytes || u.heapGoalBytes == 0 {
		return 0
	}

	goalPerLive := float64(u.heapGoalBytes) / float64(max(u.heapLiveBytes, 1))
	return uint64(float64(u.projectedBytes-targetBytes) / goalPerLive)
}

func readMemoryUsage() memoryUsage {
	samples := []metrics.Sample{
		{Name: metricGcCycles},
		{Name: metricHeapFree},
		{Name: metricHeapGoal},
		{Name: metricHeapLive},
		{Name: metricHeapObjects},
		{Name: metricHeapReleased},
		{Name: metricHeapUnused},
		{Name: metricTotal},
	}
	metrics.Read(samples)

	valueByName := make(map[string]uint64, len(samples))
	for _, sample := range samples {
		valueByName[sample.Name] = sample.Value.Uint64()
	}

	heap := valueByName[metricHeapFree] + valueByName[metricHeapObjects] + valueByName[metricHeapReleased] + valueByName[metricHeapUnused]
	outsideHeap := valueByName[metricTotal] - heap
	return memoryUsage{
		gcCycles:       valueByName[metricGcCycles],
		heapGoalBytes:  valueByName[metricHeapGoal],
		heapLiveBytes:  valueByName[metricHeapLive],
		heldBytes:      valueByName[metricTotal] - valueByName[metricHeapReleased],
		projectedBytes: valueByName[metricHeapGoal] + outsideHeap,
	}
}
