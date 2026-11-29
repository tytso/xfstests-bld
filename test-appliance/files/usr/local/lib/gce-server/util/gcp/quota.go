package gcp

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/api/compute/v1"
)

// MetricQuota holds the raw limit and remaining capacity of a single GCE quota
// metric (e.g. "CPUS", "T2A_CPUS", "SSD_TOTAL_GB", "IN_USE_ADDRESSES").
type MetricQuota struct {
	Limit     int
	Remaining int
}

// RegionQuota holds raw remaining regional quotas and all UP zones in a region.
type RegionQuota struct {
	Region  string
	Zones   []string
	Metrics map[string]MetricQuota
}

// MachineTypeInfo describes the compute resources and zonal availability of a
// GCE machine type (predefined or custom).
type MachineTypeInfo struct {
	Name     string
	Family   string
	CPUs     int
	MemoryMB int
	Zones    map[string]bool
}

// QuotasFromCompute converts a slice of compute.Quota records into a map of
// raw MetricQuota values keyed by metric name.
func QuotasFromCompute(quotas []*compute.Quota) map[string]MetricQuota {
	metrics := make(map[string]MetricQuota, len(quotas))
	for _, q := range quotas {
		if q == nil || q.Metric == "" {
			continue
		}
		rem := int(math.Floor(q.Limit - q.Usage))
		if rem < 0 {
			rem = 0
		}
		limit := int(math.Floor(q.Limit))
		if limit < 0 {
			limit = 0
		}
		metrics[q.Metric] = MetricQuota{
			Limit:     limit,
			Remaining: rem,
		}
	}
	return metrics
}

// RegionQuotaFromCompute builds a RegionQuota from a compute.Region and its UP
// zones.
func RegionQuotaFromCompute(region *compute.Region, upZones []string) *RegionQuota {
	zones := append([]string(nil), upZones...)
	sort.Strings(zones)
	return &RegionQuota{
		Region:  region.Name,
		Zones:   zones,
		Metrics: QuotasFromCompute(region.Quotas),
	}
}

// Clone returns a deep copy of RegionQuota suitable for mutable bin-packing.
func (q *RegionQuota) Clone() *RegionQuota {
	if q == nil {
		return nil
	}
	zones := append([]string(nil), q.Zones...)
	metrics := make(map[string]MetricQuota, len(q.Metrics))
	for k, v := range q.Metrics {
		metrics[k] = v
	}
	return &RegionQuota{
		Region:  q.Region,
		Zones:   zones,
		Metrics: metrics,
	}
}

// Remaining returns the remaining quota for metric, and whether the metric is
// present in this region's quota table.
func (q *RegionQuota) Remaining(metric string) (int, bool) {
	if q == nil {
		return 0, false
	}
	m, ok := q.Metrics[metric]
	return m.Remaining, ok
}

// CPUMetricFor returns the regional CPU quota metric that governs a VM of the
// given machine family (e.g. "E2", "N1", "T2A", "N2", "C3") and provisioning
// model (spot/preemptible vs standard).
//
// The second return value reports whether a dedicated preemptible quota pool is
// used (in which case GCE does not charge project-level CPUS_ALL_REGIONS).
// When no dedicated preemptible quota has a positive limit in the region, GCE
// Spot VMs fall back to the family's regular CPU quota.
func (q *RegionQuota) CPUMetricFor(family string, spot bool) (metric string, usesDedicatedPreemptible bool, ok bool) {
	if q == nil || len(q.Metrics) == 0 {
		return "", false, false
	}
	fam := strings.ToUpper(strings.TrimSpace(family))
	if spot {
		if fam != "" {
			preemptFam := "PREEMPTIBLE_" + fam + "_CPUS"
			if m, exists := q.Metrics[preemptFam]; exists && m.Limit > 0 {
				return preemptFam, true, true
			}
		}
		if m, exists := q.Metrics["PREEMPTIBLE_CPUS"]; exists && m.Limit > 0 {
			return "PREEMPTIBLE_CPUS", true, true
		}
	}
	if fam != "" {
		famMetric := fam + "_CPUS"
		if _, exists := q.Metrics[famMetric]; exists {
			return famMetric, false, true
		}
	}
	if _, exists := q.Metrics["CPUS"]; exists {
		return "CPUS", false, true
	}
	return "", false, false
}

// MachineTypeFamily returns the uppercase GCE machine family for a machine type
// name (e.g. "e2-standard-2" -> "E2", "t2a-standard-8" -> "T2A",
// "custom-4-8192" -> "N1", "f1-micro" -> "N1").
func MachineTypeFamily(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return ""
	}
	switch name {
	case "f1-micro", "g1-small":
		return "N1"
	}
	if strings.HasPrefix(name, "custom-") {
		return "N1"
	}
	prefix, _, ok := strings.Cut(name, "-")
	if !ok || prefix == "" {
		return ""
	}
	return strings.ToUpper(prefix)
}

// ParseCustomMachineType parses GCE custom machine type names:
//   - custom-<cpus>-<memMB>[-ext]            (N1)
//   - <family>-custom-<cpus>-<memMB>[-ext]   (e.g. e2, n2, n2d, n4, c4)
//   - e2-custom-{micro,small,medium}-<memMB> (shared-core E2, 2 vCPUs)
func ParseCustomMachineType(name string) (family string, cpus int, memMB int, ok bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", 0, 0, false
	}
	parts := strings.Split(name, "-")
	if len(parts) < 3 {
		return "", 0, 0, false
	}

	var rest []string
	if parts[0] == "custom" {
		family = "N1"
		rest = parts[1:]
	} else if len(parts) >= 4 && parts[1] == "custom" {
		family = strings.ToUpper(parts[0])
		rest = parts[2:]
	} else {
		return "", 0, 0, false
	}

	// Optional "-ext" extended memory suffix.
	if len(rest) == 3 && rest[2] == "ext" {
		rest = rest[:2]
	}
	if len(rest) != 2 {
		return "", 0, 0, false
	}

	if family == "E2" && (rest[0] == "micro" || rest[0] == "small" || rest[0] == "medium") {
		cpus = 2
	} else {
		c, err := strconv.Atoi(rest[0])
		if err != nil || c <= 0 {
			return "", 0, 0, false
		}
		cpus = c
	}

	mem, err := strconv.Atoi(rest[1])
	if err != nil || mem <= 0 {
		return "", 0, 0, false
	}
	return family, cpus, mem, true
}

func isMachineTypeUnavailable(mt *compute.MachineType) bool {
	if mt == nil {
		return true
	}
	if mt.Deprecated == nil {
		return false
	}
	return mt.Deprecated.State == "OBSOLETE" || mt.Deprecated.State == "DELETED"
}

func lastURLSegment(s string) string {
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		return s[idx+1:]
	}
	return s
}

func isSafeMachineTypeName(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-') {
			return false
		}
	}
	return true
}

func buildExactNameFilter(names []string) string {
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, fmt.Sprintf(`(name = "%s")`, n))
	}
	return strings.Join(parts, " OR ")
}
