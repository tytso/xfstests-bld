package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"

	"thunk.org/gce-server/util/gcp"
)

const (
	defaultBootDiskGB    = 10
	defaultScratchDiskGB = 100
	localSSDPartitionGB  = 375
	defaultPTSDiskGB     = 1024
)

var (
	gceXfstestsPath = "gce-xfstests"
	gceXfstestsEnv  = map[string]string{}
	avoidZonesPath  = "/usr/local/lib/zone-avoid-list"
)

// ResourceReq captures the GCE compute/storage requirements and compatibility
// attributes of a shard VM. Two configs may be merged onto the same shard only
// when their ResourceReq values are equal.
type ResourceReq struct {
	MachineType string
	CPUFamily   string
	CPUs        int
	MemoryMB    int
	SSDGB       int
	DiskGB      int
	LocalSSDGB  int
	Spot        bool
	Pmem        bool
	Filestore   bool
}

// ConfigSpec pairs one resolved test config (e.g. "ext4/4k") with its VM
// resource requirement.
type ConfigSpec struct {
	Config string
	Req    ResourceReq
}

// ShardPlan describes one scheduled shard VM and the configs assigned to it.
type ShardPlan struct {
	Configs []string
	Zone    string
	Region  string
	Req     ResourceReq
}

func defaultScratchSizeGB() int {
	sizeGB := defaultScratchDiskGB
	if cfg := gcp.GceConfig(); cfg != nil {
		if raw, err := cfg.Get("GCE_MIN_SCR_SIZE"); err == nil && raw != "" {
			if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > sizeGB {
				sizeGB = n
			}
		}
	}
	return sizeGB
}

func buildProbeArgs(sharder *ShardScheduler, cfg string, probeZone string) []string {
	kernel := sharder.gsKernel
	if kernel == "" {
		kernel = "none"
	}
	args := []string{
		"--no-action",
		"--instance-name", "xfstests-ltm-probe",
		"--gce-zone", probeZone,
		"--kernel", kernel,
		"--skip-kernel-arch-probe",
		"--no-email",
		"-c", cfg,
	}
	if sharder.gsBucket != "" {
		args = append(args, "--gs-bucket", sharder.gsBucket)
	}
	if sharder.bucketSubdir != "" {
		args = append(args, "--bucket-subdir", sharder.bucketSubdir)
	}
	if sharder.arch != "" {
		args = append(args, "--arch", sharder.arch)
	}
	if sharder.kernelArch != "" {
		args = append(args, "--kernel-arch", sharder.kernelArch)
	}
	if sharder.testListPath != "" {
		args = append(args, "--test-list", sharder.testListPath)
	}
	args = append(args, sharder.validArgs...)
	return args
}

func probeConfigWithNoAction(args []string, defaultScratchGB int) (ResourceReq, error) {
	cmd := exec.Command(gceXfstestsPath, args...)
	env := append(os.Environ(),
		"SKIP_GS_CONFIG_UPDATE=yes",
		"GCE_NO_NETWORK_PROBES=yes",
	)
	for k, v := range gceXfstestsEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return ResourceReq{}, fmt.Errorf("gce-xfstests --no-action failed (%w): %s", err, detail)
		}
		return ResourceReq{}, fmt.Errorf("gce-xfstests --no-action failed: %w", err)
	}
	return parseNoActionOutput(stdout.String(), defaultScratchGB)
}

// parseSizeGB parses GCE disk size strings accepted by gce-setup-scratch and
// gce-setup-pts (plain GB integers, "<N>GB", or "<N>TB").
func parseSizeGB(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	mult := 1
	if strings.HasSuffix(raw, "TB") {
		raw = strings.TrimSuffix(raw, "TB")
		mult = 1024
	} else if strings.HasSuffix(raw, "GB") {
		raw = strings.TrimSuffix(raw, "GB")
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n * mult, true
}

// parseDiskSpec mirrors test-appliance/files/usr/local/lib/gce-setup-scratch
// for --gce-disk-spec values of the form:
//
//	[zonal|regional/][pd-][balanced|extreme|ssd|standard][/SIZE]
//
// It returns (ssdGB, nonSSDGB). Regional disks maintain two replicas, so their
// quota impact is doubled.
func parseDiskSpec(spec string, defaultScratchGB int) (ssdGB int, diskGB int) {
	if defaultScratchGB <= 0 {
		defaultScratchGB = defaultScratchDiskGB
	}
	scopeMult := 1
	diskType := "pd-ssd"
	sizeGB := defaultScratchGB

	spec = strings.TrimSpace(spec)
	if spec != "" {
		parts := strings.Split(spec, "/")
		if len(parts) >= 3 || parts[0] == "zonal" || parts[0] == "regional" {
			if parts[0] == "regional" {
				scopeMult = 2
			}
			parts = parts[1:]
		}
		if len(parts) >= 1 && parts[0] != "" {
			switch parts[0] {
			case "balanced", "pd-balanced":
				diskType = "pd-balanced"
			case "extreme", "pd-extreme":
				diskType = "pd-extreme"
			case "ssd", "pd-ssd":
				diskType = "pd-ssd"
			case "standard", "pd-standard":
				diskType = "pd-standard"
			}
		}
		if len(parts) >= 2 && parts[1] != "" {
			if parsed, ok := parseSizeGB(parts[1]); ok {
				sizeGB = parsed
			}
		}
	}

	totalGB := sizeGB * scopeMult
	if diskType == "pd-ssd" || diskType == "pd-extreme" {
		return totalGB, 0
	}
	return 0, totalGB
}

// parseNoActionOutput extracts the VM machine type, disk/SSD requirements,
// provisioning model, and compatibility flags from the output of
// `gce-xfstests --no-action`.
func parseNoActionOutput(output string, defaultScratchGB int) (ResourceReq, error) {
	if defaultScratchGB <= 0 {
		defaultScratchGB = defaultScratchDiskGB
	}

	var tokens []string
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		hasGcloud := false
		hasCreate := false
		for i, f := range fields {
			if f == "gcloud" {
				hasGcloud = true
			}
			if f == "instances" && i+1 < len(fields) && fields[i+1] == "create" {
				hasCreate = true
			}
		}
		if hasGcloud && hasCreate {
			tokens = fields
			break
		}
	}
	if len(tokens) == 0 {
		return ResourceReq{}, fmt.Errorf("could not find gcloud instances create command in gce-xfstests --no-action output: %q", strings.TrimSpace(output))
	}

	var req ResourceReq
	var hasLocalSSD bool
	var isPTS bool
	var diskSpec string
	ptsSizeGB := defaultPTSDiskGB

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case tok == "--machine-type" && i+1 < len(tokens):
			req.MachineType = tokens[i+1]
			i++
		case strings.HasPrefix(tok, "--machine-type="):
			req.MachineType = strings.TrimPrefix(tok, "--machine-type=")
		case tok == "--local-ssd" || strings.HasPrefix(tok, "--local-ssd="):
			hasLocalSSD = true
		case tok == "--preemptible" || tok == "--provisioning-model=SPOT":
			req.Spot = true
		case tok == "--provisioning-model" && i+1 < len(tokens):
			if strings.EqualFold(tokens[i+1], "SPOT") {
				req.Spot = true
			}
			i++
		case tok == "--metadata":
			// Metadata value is space-separated key=value pairs prefixed with "^ ^"
			// until the next gcloud flag.
			for j := i + 1; j < len(tokens); j++ {
				mtok := tokens[j]
				if strings.HasPrefix(mtok, "--") {
					break
				}
				i = j
				mtok = strings.TrimPrefix(mtok, "^")
				mtok = strings.Trim(mtok, `"`)
				switch {
				case strings.HasPrefix(mtok, "disk_spec="):
					diskSpec = strings.TrimPrefix(mtok, "disk_spec=")
				case mtok == "cmd=pts":
					isPTS = true
				case strings.HasPrefix(mtok, "pts_size="):
					if n, ok := parseSizeGB(strings.TrimPrefix(mtok, "pts_size=")); ok {
						ptsSizeGB = n
					}
				case strings.HasPrefix(mtok, "kopt=") && strings.Contains(mtok, "memmap="):
					req.Pmem = true
				case strings.HasPrefix(mtok, "nfssrv=filestore"):
					req.Filestore = true
				}
			}
		}
	}

	if req.MachineType == "" {
		return ResourceReq{}, fmt.Errorf("gce-xfstests --no-action output did not specify --machine-type")
	}

	req.CPUFamily = gcp.MachineTypeFamily(req.MachineType)
	req.DiskGB = defaultBootDiskGB

	switch {
	case hasLocalSSD:
		req.LocalSSDGB = localSSDPartitionGB
		req.SSDGB = 0
	case isPTS:
		req.SSDGB = ptsSizeGB
	default:
		ssdGB, scratchDiskGB := parseDiskSpec(diskSpec, defaultScratchGB)
		req.SSDGB = ssdGB
		req.DiskGB += scratchDiskGB
	}

	return req, nil
}

func parseAvoidZones(content string) map[string]bool {
	avoid := make(map[string]bool)
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		avoid[line] = true
	}
	return avoid
}

func compareResourceReqDesc(a, b ResourceReq) int {
	if a.CPUs != b.CPUs {
		if a.CPUs > b.CPUs {
			return -1
		}
		return 1
	}
	if a.MemoryMB != b.MemoryMB {
		if a.MemoryMB > b.MemoryMB {
			return -1
		}
		return 1
	}
	aStorage := a.SSDGB + a.LocalSSDGB
	bStorage := b.SSDGB + b.LocalSSDGB
	if aStorage != bStorage {
		if aStorage > bStorage {
			return -1
		}
		return 1
	}
	if a.DiskGB != b.DiskGB {
		if a.DiskGB > b.DiskGB {
			return -1
		}
		return 1
	}
	if a.MachineType != b.MachineType {
		if a.MachineType < b.MachineType {
			return -1
		}
		return 1
	}
	if a.Pmem != b.Pmem {
		if a.Pmem {
			return -1
		}
		return 1
	}
	if a.Filestore != b.Filestore {
		if a.Filestore {
			return -1
		}
		return 1
	}
	if a.Spot != b.Spot {
		if !a.Spot {
			return -1
		}
		return 1
	}
	return 0
}

type regionPool struct {
	quota         *gcp.RegionQuota
	sameContinent bool
	zoneCursors   map[string]int
}

func (p *regionPool) shardCapacity(req ResourceReq, availZones map[string]bool) int {
	if len(p.eligibleZones(availZones)) == 0 {
		return 0
	}
	cpuMetric, _, hasCPU := p.quota.CPUMetricFor(req.CPUFamily, req.Spot)
	if !hasCPU || req.CPUs <= 0 {
		return 0
	}
	cap := p.quota.Metrics[cpuMetric].Remaining / req.CPUs
	if cap <= 0 {
		return 0
	}
	if req.CPUFamily != "" && req.MemoryMB > 0 {
		cand := req.CPUFamily + "_MEMORY"
		if m, exists := p.quota.Metrics[cand]; exists {
			needMemGB := (req.MemoryMB + 1023) / 1024
			if needMemGB > 0 {
				if c := m.Remaining / needMemGB; c < cap {
					cap = c
				}
			}
		}
	}
	if m, exists := p.quota.Metrics["IN_USE_ADDRESSES"]; !exists {
		return 0
	} else if m.Remaining < cap {
		cap = m.Remaining
	}
	if m, exists := p.quota.Metrics["INSTANCES"]; exists && m.Remaining < cap {
		cap = m.Remaining
	}
	if req.SSDGB > 0 {
		if m, exists := p.quota.Metrics["SSD_TOTAL_GB"]; !exists {
			return 0
		} else if c := m.Remaining / req.SSDGB; c < cap {
			cap = c
		}
	}
	if req.DiskGB > 0 {
		if m, exists := p.quota.Metrics["DISKS_TOTAL_GB"]; exists {
			if c := m.Remaining / req.DiskGB; c < cap {
				cap = c
			}
		}
	}
	if req.LocalSSDGB > 0 {
		if mName, exists := p.localSSDMetric(req); exists {
			if c := p.quota.Metrics[mName].Remaining / req.LocalSSDGB; c < cap {
				cap = c
			}
		}
	}
	if cap < 0 {
		return 0
	}
	return cap
}

// poolWeight returns a region's sampling weight for spreading runs across
// regions. The weight scales with the region's effective shard capacity for
// the requested configs (after deducting in-flight reservations) and is
// penalized by the number of active LTM shards already placed in that region.
func poolWeight(
	p *regionPool,
	groups []*reqGroup,
	availZones map[string]map[string]bool,
	activeByRegion map[string]int,
) float64 {
	var capSum float64
	totalConfigs := 0
	for _, grp := range groups {
		c := p.shardCapacity(grp.req, availZones[grp.req.MachineType])
		capSum += float64(c * len(grp.configs))
		totalConfigs += len(grp.configs)
	}
	if totalConfigs == 0 || capSum <= 0 {
		return 0
	}
	avgCap := capSum / float64(totalConfigs)
	active := activeByRegion[p.quota.Region]
	if active < 0 {
		active = 0
	}
	return avgCap / float64(1+active)
}

func weightedOrderPools(
	pools []*regionPool,
	groups []*reqGroup,
	availZones map[string]map[string]bool,
	activeByRegion map[string]int,
	shuffle func(n int, swap func(i, j int)),
	randFloat func() float64,
) []*regionPool {
	if len(pools) <= 1 {
		return pools
	}
	if randFloat == nil {
		if shuffle != nil {
			shuffle(len(pools), func(i, j int) { pools[i], pools[j] = pools[j], pools[i] })
		}
		return pools
	}

	type weightedPool struct {
		pool   *regionPool
		weight float64
	}
	var pos []weightedPool
	var zero []*regionPool
	totalW := 0.0
	for _, p := range pools {
		w := poolWeight(p, groups, availZones, activeByRegion)
		if w > 0 {
			pos = append(pos, weightedPool{pool: p, weight: w})
			totalW += w
		} else {
			zero = append(zero, p)
		}
	}

	out := make([]*regionPool, 0, len(pools))
	for len(pos) > 0 {
		u := randFloat()
		if u < 0 {
			u = 0
		} else if u >= 1 {
			u = 0.9999999999999999
		}
		target := u * totalW
		chosen := len(pos) - 1
		acc := 0.0
		for i, wp := range pos {
			acc += wp.weight
			if target < acc {
				chosen = i
				break
			}
		}
		out = append(out, pos[chosen].pool)
		totalW -= pos[chosen].weight
		if totalW < 0 {
			totalW = 0
		}
		pos = append(pos[:chosen], pos[chosen+1:]...)
	}

	if shuffle != nil && len(zero) > 1 {
		shuffle(len(zero), func(i, j int) { zero[i], zero[j] = zero[j], zero[i] })
	}
	out = append(out, zero...)
	return out
}

func buildRegionPools(
	regions []*gcp.RegionQuota,
	continent string,
	avoidZones map[string]bool,
	shuffle func(n int, swap func(i, j int)),
) []*regionPool {
	return buildRegionPoolsWeighted(regions, continent, avoidZones, nil, nil, nil, shuffle, nil)
}

func buildRegionPoolsWeighted(
	regions []*gcp.RegionQuota,
	continent string,
	avoidZones map[string]bool,
	groups []*reqGroup,
	availZones map[string]map[string]bool,
	activeByRegion map[string]int,
	shuffle func(n int, swap func(i, j int)),
	randFloat func() float64,
) []*regionPool {
	var tier1, tier2 []*regionPool
	contPrefix := ""
	if continent != "" {
		contPrefix = continent + "-"
	}
	for _, rq := range regions {
		if rq == nil {
			continue
		}
		filteredZones := make([]string, 0, len(rq.Zones))
		for _, z := range rq.Zones {
			if avoidZones[z] {
				continue
			}
			filteredZones = append(filteredZones, z)
		}
		if len(filteredZones) == 0 {
			continue
		}
		if shuffle != nil && len(filteredZones) > 1 {
			shuffle(len(filteredZones), func(i, j int) {
				filteredZones[i], filteredZones[j] = filteredZones[j], filteredZones[i]
			})
		}
		cloned := rq.Clone()
		cloned.Zones = filteredZones
		pool := &regionPool{
			quota:         cloned,
			sameContinent: contPrefix != "" && strings.HasPrefix(cloned.Region, contPrefix),
			zoneCursors:   make(map[string]int),
		}
		if pool.sameContinent {
			tier1 = append(tier1, pool)
		} else {
			tier2 = append(tier2, pool)
		}
	}

	if randFloat != nil && len(groups) > 0 {
		tier1 = weightedOrderPools(tier1, groups, availZones, activeByRegion, shuffle, randFloat)
		tier2 = weightedOrderPools(tier2, groups, availZones, activeByRegion, shuffle, randFloat)
	} else if shuffle != nil {
		if len(tier1) > 1 {
			shuffle(len(tier1), func(i, j int) { tier1[i], tier1[j] = tier1[j], tier1[i] })
		}
		if len(tier2) > 1 {
			shuffle(len(tier2), func(i, j int) { tier2[i], tier2[j] = tier2[j], tier2[i] })
		}
	}

	pools := make([]*regionPool, 0, len(tier1)+len(tier2))
	pools = append(pools, tier1...)
	pools = append(pools, tier2...)
	return pools
}

func cloneGlobalQuotas(src map[string]gcp.MetricQuota) map[string]gcp.MetricQuota {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]gcp.MetricQuota, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func (p *regionPool) eligibleZones(availZones map[string]bool) []string {
	if len(availZones) == 0 {
		return nil
	}
	var eligible []string
	for _, z := range p.quota.Zones {
		if availZones[z] {
			eligible = append(eligible, z)
		}
	}
	return eligible
}

func (p *regionPool) localSSDMetric(req ResourceReq) (string, bool) {
	if req.Spot {
		if m, ok := p.quota.Metrics["PREEMPTIBLE_LOCAL_SSD_GB"]; ok && m.Limit > 0 {
			return "PREEMPTIBLE_LOCAL_SSD_GB", true
		}
	}
	if _, ok := p.quota.Metrics["LOCAL_SSD_TOTAL_GB"]; ok {
		return "LOCAL_SSD_TOTAL_GB", true
	}
	return "", false
}

// tryAllocate attempts to reserve one VM with req in region pool p. On success
// it deducts all consumed regional (and global) quotas and returns the chosen
// zone; on failure it leaves quotas unchanged and returns the bottleneck name.
func (p *regionPool) tryAllocate(
	req ResourceReq,
	availZones map[string]bool,
	globalQuotas map[string]gcp.MetricQuota,
) (zone string, bottleneck string, ok bool) {
	eligible := p.eligibleZones(availZones)
	if len(eligible) == 0 {
		return "", "machine_type_unavailable", false
	}

	cpuMetric, usesDedicatedPreempt, hasCPU := p.quota.CPUMetricFor(req.CPUFamily, req.Spot)
	if !hasCPU {
		if req.CPUFamily != "" {
			return "", req.CPUFamily + "_CPUS", false
		}
		return "", "CPUS", false
	}
	if p.quota.Metrics[cpuMetric].Remaining < req.CPUs {
		return "", cpuMetric, false
	}

	deductGlobalCPUs := false
	if !usesDedicatedPreempt && globalQuotas != nil {
		if g, exists := globalQuotas["CPUS_ALL_REGIONS"]; exists {
			if g.Remaining < req.CPUs {
				return "", "CPUS_ALL_REGIONS", false
			}
			deductGlobalCPUs = true
		}
	}

	memMetric := ""
	needMemGB := 0
	if req.CPUFamily != "" && req.MemoryMB > 0 {
		cand := req.CPUFamily + "_MEMORY"
		if m, exists := p.quota.Metrics[cand]; exists {
			needMemGB = (req.MemoryMB + 1023) / 1024
			if m.Remaining < needMemGB {
				return "", cand, false
			}
			memMetric = cand
		}
	}

	if m, exists := p.quota.Metrics["IN_USE_ADDRESSES"]; !exists || m.Remaining < 1 {
		return "", "IN_USE_ADDRESSES", false
	}

	deductInstances := false
	if m, exists := p.quota.Metrics["INSTANCES"]; exists {
		if m.Remaining < 1 {
			return "", "INSTANCES", false
		}
		deductInstances = true
	}

	if req.SSDGB > 0 {
		if m, exists := p.quota.Metrics["SSD_TOTAL_GB"]; !exists || m.Remaining < req.SSDGB {
			return "", "SSD_TOTAL_GB", false
		}
	}

	deductDisks := false
	if req.DiskGB > 0 {
		if m, exists := p.quota.Metrics["DISKS_TOTAL_GB"]; exists {
			if m.Remaining < req.DiskGB {
				return "", "DISKS_TOTAL_GB", false
			}
			deductDisks = true
		}
	}

	localSSDMetric := ""
	if req.LocalSSDGB > 0 {
		if mName, exists := p.localSSDMetric(req); exists {
			if p.quota.Metrics[mName].Remaining < req.LocalSSDGB {
				return "", mName, false
			}
			localSSDMetric = mName
		}
	}

	// All checks passed: commit deductions and pick a zone round-robin.
	dec := func(metric string, amount int) {
		m := p.quota.Metrics[metric]
		m.Remaining -= amount
		p.quota.Metrics[metric] = m
	}
	dec(cpuMetric, req.CPUs)
	if deductGlobalCPUs {
		g := globalQuotas["CPUS_ALL_REGIONS"]
		g.Remaining -= req.CPUs
		globalQuotas["CPUS_ALL_REGIONS"] = g
	}
	if memMetric != "" {
		dec(memMetric, needMemGB)
	}
	dec("IN_USE_ADDRESSES", 1)
	if deductInstances {
		dec("INSTANCES", 1)
	}
	if req.SSDGB > 0 {
		dec("SSD_TOTAL_GB", req.SSDGB)
	}
	if deductDisks {
		dec("DISKS_TOTAL_GB", req.DiskGB)
	}
	if localSSDMetric != "" {
		dec(localSSDMetric, req.LocalSSDGB)
	}

	cursor := p.zoneCursors[req.MachineType]
	zone = eligible[cursor%len(eligible)]
	p.zoneCursors[req.MachineType] = cursor + 1
	return zone, "", true
}

func firstFitAllocate(
	pools []*regionPool,
	req ResourceReq,
	availZones map[string]bool,
	globalQuotas map[string]gcp.MetricQuota,
) (zone string, region string, bottlenecks []string, ok bool) {
	seenBottlenecks := make(map[string]bool)
	anyZoneSupported := false

	for _, pool := range pools {
		z, reason, allocated := pool.tryAllocate(req, availZones, globalQuotas)
		if allocated {
			return z, pool.quota.Region, nil, true
		}
		if reason != "machine_type_unavailable" {
			anyZoneSupported = true
			if reason != "" && !seenBottlenecks[reason] {
				seenBottlenecks[reason] = true
				bottlenecks = append(bottlenecks, reason)
			}
		}
	}
	if !anyZoneSupported {
		return "", "", nil, false
	}
	sort.Strings(bottlenecks)
	return "", "", bottlenecks, false
}

type reqGroup struct {
	req     ResourceReq
	configs []string
}

type placedSlot struct {
	zone   string
	region string
}

// planShards packs configs into shard VMs across regions using
// first-fit-decreasing (FFD). When quota or maxShards prevents giving every
// config its own VM, configs are merged round-robin strictly within the same
// ResourceReq class.
func planShards(
	specs []ConfigSpec,
	regions []*gcp.RegionQuota,
	globalQuotas map[string]gcp.MetricQuota,
	availZones map[string]map[string]bool,
	continent string,
	avoidZones map[string]bool,
	maxShards int,
	shuffle func(n int, swap func(i, j int)),
) ([]ShardPlan, error) {
	return planShardsWithSpread(specs, regions, globalQuotas, availZones, continent, avoidZones, maxShards, nil, shuffle, nil)
}

func planShardsWithSpread(
	specs []ConfigSpec,
	regions []*gcp.RegionQuota,
	globalQuotas map[string]gcp.MetricQuota,
	availZones map[string]map[string]bool,
	continent string,
	avoidZones map[string]bool,
	maxShards int,
	activeByRegion map[string]int,
	shuffle func(n int, swap func(i, j int)),
	randFloat func() float64,
) ([]ShardPlan, error) {
	if len(specs) == 0 {
		return nil, fmt.Errorf("no test configurations to schedule")
	}

	// Group configs by exact ResourceReq while preserving config order within
	// each group.
	groupIndex := make(map[ResourceReq]int)
	var groups []*reqGroup
	for _, sp := range specs {
		if sp.Req.CPUs <= 0 {
			return nil, fmt.Errorf("invalid resource requirement for %s: machine type %q has %d vCPUs",
				sp.Config, sp.Req.MachineType, sp.Req.CPUs)
		}
		idx, ok := groupIndex[sp.Req]
		if !ok {
			idx = len(groups)
			groupIndex[sp.Req] = idx
			groups = append(groups, &reqGroup{req: sp.Req})
		}
		groups[idx].configs = append(groups[idx].configs, sp.Config)
	}

	if maxShards > 0 && maxShards < len(groups) {
		return nil, fmt.Errorf("max_shards (%d) is smaller than the number of distinct VM resource requirements (%d)",
			maxShards, len(groups))
	}

	// Sort requirement groups by decreasing resource demand (FFD order).
	sort.SliceStable(groups, func(i, j int) bool {
		return compareResourceReqDesc(groups[i].req, groups[j].req) < 0
	})

	// Build base region order once (quota- and load-weighted within each
	// continent tier when randFloat is provided) so Attempt 1 and Attempt 2
	// use a consistent region order.
	basePools := buildRegionPoolsWeighted(regions, continent, avoidZones, groups, availZones, activeByRegion, shuffle, randFloat)
	if len(basePools) == 0 {
		return nil, fmt.Errorf("no available GCE zones after filtering region and zone avoid lists")
	}

	clonePools := func() []*regionPool {
		out := make([]*regionPool, len(basePools))
		for i, p := range basePools {
			out[i] = &regionPool{
				quota:         p.quota.Clone(),
				sameContinent: p.sameContinent,
				zoneCursors:   make(map[string]int),
			}
		}
		return out
	}

	// Attempt 1: Pure First-Fit-Decreasing giving every config its own shard.
	// Succeeds whenever quota and maxShards allow 1 config per shard, avoiding
	// any fragmentation between requirement groups.
	if maxShards == 0 || len(specs) <= maxShards {
		sortedSpecs := append([]ConfigSpec(nil), specs...)
		sort.SliceStable(sortedSpecs, func(i, j int) bool {
			if c := compareResourceReqDesc(sortedSpecs[i].Req, sortedSpecs[j].Req); c != 0 {
				return c < 0
			}
			return sortedSpecs[i].Config < sortedSpecs[j].Config
		})

		pools := clonePools()
		gQuotas := cloneGlobalQuotas(globalQuotas)
		plans := make([]ShardPlan, 0, len(sortedSpecs))
		allFit := true
		for _, sp := range sortedSpecs {
			z, reg, _, ok := firstFitAllocate(pools, sp.Req, availZones[sp.Req.MachineType], gQuotas)
			if !ok {
				allFit = false
				break
			}
			plans = append(plans, ShardPlan{
				Configs: []string{sp.Config},
				Zone:    z,
				Region:  reg,
				Req:     sp.Req,
			})
		}
		if allFit {
			return plans, nil
		}
	}

	// Attempt 2: Quota-constrained two-phase FFD with same-requirement merging.
	pools := clonePools()
	gQuotas := cloneGlobalQuotas(globalQuotas)
	slots := make([][]placedSlot, len(groups))
	totalPlaced := 0

	// Phase 1: Guarantee at least 1 shard per requirement group (in FFD order).
	for i, grp := range groups {
		z, reg, bottlenecks, ok := firstFitAllocate(pools, grp.req, availZones[grp.req.MachineType], gQuotas)
		if !ok {
			if len(bottlenecks) == 0 {
				return nil, fmt.Errorf("no available GCE zone supports machine type %s (for configs: %s)",
					grp.req.MachineType, strings.Join(grp.configs, ","))
			}
			return nil, fmt.Errorf("insufficient GCE quota (%s) for machine type %s (%d vCPUs, %d MB RAM, %d GB SSD) for configs: %s",
				strings.Join(bottlenecks, ", "), grp.req.MachineType, grp.req.CPUs, grp.req.MemoryMB, grp.req.SSDGB,
				strings.Join(grp.configs, ","))
		}
		slots[i] = append(slots[i], placedSlot{zone: z, region: reg})
		totalPlaced++
	}

	// Phase 2: Expand additional shards for groups with > 1 config, prioritizing
	// the group with the highest configs-per-shard ratio (tie-break: larger
	// resource requirement first). Skip any group that cannot fit so smaller
	// groups can still use leftover quota gaps.
	blocked := make([]bool, len(groups))
	for {
		if maxShards > 0 && totalPlaced >= maxShards {
			break
		}
		bestIdx := -1
		for i, grp := range groups {
			if blocked[i] || len(slots[i]) >= len(grp.configs) {
				continue
			}
			if bestIdx == -1 {
				bestIdx = i
				continue
			}
			// Compare configs[i]/slots[i] > configs[best]/slots[best] using
			// exact integer cross-multiplication.
			lhs := len(grp.configs) * len(slots[bestIdx])
			rhs := len(groups[bestIdx].configs) * len(slots[i])
			if lhs > rhs {
				bestIdx = i
			}
			// Equal ratio keeps earlier index, which is larger by FFD sort.
		}
		if bestIdx == -1 {
			break
		}
		grp := groups[bestIdx]
		z, reg, _, ok := firstFitAllocate(pools, grp.req, availZones[grp.req.MachineType], gQuotas)
		if !ok {
			blocked[bestIdx] = true
			continue
		}
		slots[bestIdx] = append(slots[bestIdx], placedSlot{zone: z, region: reg})
		totalPlaced++
	}

	// Phase 3: Distribute each group's configs round-robin across its own
	// placed shard slots so configs with different requirements never mix.
	plans := make([]ShardPlan, 0, totalPlaced)
	for i, grp := range groups {
		grpSlots := slots[i]
		buckets := make([][]string, len(grpSlots))
		for cIdx, cfg := range grp.configs {
			bIdx := cIdx % len(grpSlots)
			buckets[bIdx] = append(buckets[bIdx], cfg)
		}
		for sIdx, slot := range grpSlots {
			plans = append(plans, ShardPlan{
				Configs: buckets[sIdx],
				Zone:    slot.zone,
				Region:  slot.region,
				Req:     grp.req,
			})
		}
	}

	return plans, nil
}
