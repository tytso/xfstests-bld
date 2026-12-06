package main

import (
	"sync"
	"time"

	"thunk.org/gce-server/util/gcp"

	"google.golang.org/api/compute/v1"
)

const defaultQuotaPropagationGrace = 30 * time.Second

// quotaReservation tracks one scheduled shard's in-flight GCE quota usage so
// concurrent ShardSchedulers do not overcommit a region before the VM and its
// deferred scratch disk (created inside the guest by gce-setup-scratch /
// gce-setup-pts) appear in GCE's live regional quota API.
//
// Each reservation progresses through two independent materialization phases:
//   - VM phase: CPUs, CPUS_ALL_REGIONS, family memory, IN_USE_ADDRESSES,
//     INSTANCES, local SSD, and boot disk. Materialized once `gce-xfstests`
//     finishes creating the instance (or GetInstanceInfo succeeds).
//   - Deferred disk phase: pd-ssd/pd-extreme (SSD_TOTAL_GB) or non-SSD scratch
//     disk (DISKS_TOTAL_GB beyond defaultBootDiskGB). Materialized once
//     GetInstanceInfo observes an attached non-boot persistent disk (or tests
//     start on configs without a scratch disk).
//
// After each phase materializes, its pending deduction remains active for
// quotaPropagationGrace to cover GCE quota-API propagation lag and any
// concurrent GetAllRegionsQuota call, and then expires to avoid double-counting
// long-running shards. The shard remains counted in activeByRegion until
// Release() is called when the shard finishes or fails to launch.
type quotaReservation struct {
	region             string
	req                ResourceReq
	deductGlobalCPUs   bool
	vmMaterialized     bool
	vmMaterializedAt   time.Time
	hasDeferredDisk    bool
	diskMaterialized   bool
	diskMaterializedAt time.Time
}

type quotaLedger struct {
	// scheduleMu serializes the quota-fetch -> deduct-pending -> planShards ->
	// Reserve critical section across concurrent ShardSchedulers. Worker
	// lifecycle calls (Mark* / Release) only acquire mu, never scheduleMu.
	scheduleMu sync.Mutex

	mu      sync.Mutex
	nextID  uint64
	entries map[uint64]*quotaReservation
	grace   time.Duration
	nowFn   func() time.Time
}

var defaultQuotaLedger = newQuotaLedger()

func newQuotaLedger() *quotaLedger {
	return &quotaLedger{
		entries: make(map[uint64]*quotaReservation),
		grace:   defaultQuotaPropagationGrace,
		nowFn:   time.Now,
	}
}

func (l *quotaLedger) now() time.Time {
	if l != nil && l.nowFn != nil {
		return l.nowFn()
	}
	return time.Now()
}

func splitDiskReq(req ResourceReq) (bootGB int, scratchDiskGB int, hasDeferredDisk bool) {
	if req.DiskGB > defaultBootDiskGB {
		bootGB = defaultBootDiskGB
		scratchDiskGB = req.DiskGB - defaultBootDiskGB
	} else if req.DiskGB > 0 {
		bootGB = req.DiskGB
	}
	hasDeferredDisk = req.SSDGB > 0 || scratchDiskGB > 0
	return bootGB, scratchDiskGB, hasDeferredDisk
}

func decMetricClamped(metrics map[string]gcp.MetricQuota, name string, amount int) {
	if amount <= 0 || metrics == nil {
		return
	}
	m, ok := metrics[name]
	if !ok {
		return
	}
	m.Remaining -= amount
	if m.Remaining < 0 {
		m.Remaining = 0
	}
	metrics[name] = m
}

func deductPendingVM(rq *gcp.RegionQuota, globalQuotas map[string]gcp.MetricQuota, e *quotaReservation) {
	bootGB, _, _ := splitDiskReq(e.req)
	deductGlobal := e.deductGlobalCPUs
	if rq != nil {
		if cpuMetric, usesDedicatedPreempt, hasCPU := rq.CPUMetricFor(e.req.CPUFamily, e.req.Spot); hasCPU {
			decMetricClamped(rq.Metrics, cpuMetric, e.req.CPUs)
			deductGlobal = !usesDedicatedPreempt
		}
		if e.req.CPUFamily != "" && e.req.MemoryMB > 0 {
			needMemGB := (e.req.MemoryMB + 1023) / 1024
			decMetricClamped(rq.Metrics, e.req.CPUFamily+"_MEMORY", needMemGB)
		}
		decMetricClamped(rq.Metrics, "IN_USE_ADDRESSES", 1)
		decMetricClamped(rq.Metrics, "INSTANCES", 1)
		if bootGB > 0 {
			decMetricClamped(rq.Metrics, "DISKS_TOTAL_GB", bootGB)
		}
		if e.req.LocalSSDGB > 0 {
			pool := regionPool{quota: rq}
			if mName, ok := pool.localSSDMetric(e.req); ok {
				decMetricClamped(rq.Metrics, mName, e.req.LocalSSDGB)
			}
		}
	}
	if deductGlobal && globalQuotas != nil && e.req.CPUs > 0 {
		decMetricClamped(globalQuotas, "CPUS_ALL_REGIONS", e.req.CPUs)
	}
}

func deductPendingDisk(rq *gcp.RegionQuota, e *quotaReservation) {
	if rq == nil {
		return
	}
	_, scratchDiskGB, _ := splitDiskReq(e.req)
	if e.req.SSDGB > 0 {
		decMetricClamped(rq.Metrics, "SSD_TOTAL_GB", e.req.SSDGB)
	}
	if scratchDiskGB > 0 {
		decMetricClamped(rq.Metrics, "DISKS_TOTAL_GB", scratchDiskGB)
	}
}

// ApplyAndCount clones regions and globalQuotas, deducts all still-pending
// (or within-grace) in-flight reservations, and returns the adjusted quotas
// together with the count of currently active LTM shards per region.
func (l *quotaLedger) ApplyAndCount(
	regions []*gcp.RegionQuota,
	globalQuotas map[string]gcp.MetricQuota,
) ([]*gcp.RegionQuota, map[string]gcp.MetricQuota, map[string]int) {
	adjRegions := make([]*gcp.RegionQuota, len(regions))
	regionByName := make(map[string]*gcp.RegionQuota, len(regions))
	for i, rq := range regions {
		if rq == nil {
			continue
		}
		cloned := rq.Clone()
		adjRegions[i] = cloned
		regionByName[cloned.Region] = cloned
	}
	adjGlobal := cloneGlobalQuotas(globalQuotas)
	activeByRegion := make(map[string]int)

	if l == nil {
		return adjRegions, adjGlobal, activeByRegion
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	for _, e := range l.entries {
		if e.region != "" {
			activeByRegion[e.region]++
		}
		vmPending := !e.vmMaterialized || now.Sub(e.vmMaterializedAt) < l.grace
		diskPending := e.hasDeferredDisk && (!e.diskMaterialized || now.Sub(e.diskMaterializedAt) < l.grace)
		if !vmPending && !diskPending {
			continue
		}
		rq := regionByName[e.region]
		if vmPending {
			deductPendingVM(rq, adjGlobal, e)
		}
		if diskPending {
			deductPendingDisk(rq, e)
		}
	}
	return adjRegions, adjGlobal, activeByRegion
}

// Reserve records in-flight reservations for each planned shard and returns
// the reservation IDs in the same order as plans.
func (l *quotaLedger) Reserve(plans []ShardPlan, regions []*gcp.RegionQuota) []uint64 {
	if l == nil || len(plans) == 0 {
		return nil
	}
	regionByName := make(map[string]*gcp.RegionQuota, len(regions))
	for _, rq := range regions {
		if rq != nil {
			regionByName[rq.Region] = rq
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	ids := make([]uint64, len(plans))
	for i, p := range plans {
		_, _, hasDeferredDisk := splitDiskReq(p.Req)
		deductGlobal := !p.Req.Spot
		if rq := regionByName[p.Region]; rq != nil {
			if _, usesDedicatedPreempt, hasCPU := rq.CPUMetricFor(p.Req.CPUFamily, p.Req.Spot); hasCPU {
				deductGlobal = !usesDedicatedPreempt
			}
		}
		l.nextID++
		id := l.nextID
		l.entries[id] = &quotaReservation{
			region:           p.Region,
			req:              p.Req,
			deductGlobalCPUs: deductGlobal,
			hasDeferredDisk:  hasDeferredDisk,
		}
		ids[i] = id
	}
	return ids
}

// MarkVMMaterialized records that the shard's GCE VM instance has been created.
// Idempotent: subsequent calls keep the original materialization timestamp.
func (l *quotaLedger) MarkVMMaterialized(id uint64) {
	if l == nil || id == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if e, ok := l.entries[id]; ok && !e.vmMaterialized {
		e.vmMaterialized = true
		e.vmMaterializedAt = l.now()
	}
}

// MarkDiskMaterialized records that the shard's deferred scratch/PTS disk has
// been created/attached (or that tests started without needing one).
// Idempotent: subsequent calls keep the original materialization timestamp.
func (l *quotaLedger) MarkDiskMaterialized(id uint64) {
	if l == nil || id == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if e, ok := l.entries[id]; ok && e.hasDeferredDisk && !e.diskMaterialized {
		e.diskMaterialized = true
		e.diskMaterializedAt = l.now()
	}
}

// Release immediately removes a shard's reservation (on launch failure, shard
// exit, or sharder cleanup). Idempotent.
func (l *quotaLedger) Release(id uint64) {
	if l == nil || id == 0 {
		return
	}
	l.mu.Lock()
	delete(l.entries, id)
	l.mu.Unlock()
}

// hasAttachedScratchDisk reports whether a GCE instance has an attached
// non-boot persistent disk (such as the scratch disk created by
// gce-setup-scratch or the pts disk created by gce-setup-pts).
func hasAttachedScratchDisk(inst *compute.Instance) bool {
	if inst == nil {
		return false
	}
	for _, d := range inst.Disks {
		if d == nil || d.Boot {
			continue
		}
		if d.Type == "PERSISTENT" || d.DeviceName == "scratch" || d.DeviceName == "pts" {
			return true
		}
	}
	return false
}
