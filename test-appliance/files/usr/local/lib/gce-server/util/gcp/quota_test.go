package gcp

import (
	"reflect"
	"testing"

	"google.golang.org/api/compute/v1"
)

func TestMachineTypeFamily(t *testing.T) {
	cases := map[string]string{
		"f1-micro":          "N1",
		"g1-small":          "N1",
		"custom-4-8192":     "N1",
		"custom-4-8192-ext": "N1",
		"e2-standard-2":     "E2",
		"e2-highmem-4":      "E2",
		"e2-custom-4-8192":  "E2",
		"n1-standard-2":     "N1",
		"n2-standard-4":     "N2",
		"n2d-standard-8":    "N2D",
		"t2a-standard-2":    "T2A",
		"t2a-standard-8":    "T2A",
		"t2d-standard-4":    "T2D",
		"c2-standard-4":     "C2",
		"c3-standard-4":     "C3",
		"c4a-standard-4":    "C4A",
		"m1-ultramem-40":    "M1",
		"":                  "",
		"invalid":           "",
	}
	for mt, want := range cases {
		if got := MachineTypeFamily(mt); got != want {
			t.Errorf("MachineTypeFamily(%q) = %q, want %q", mt, got, want)
		}
	}
}

func TestParseCustomMachineType(t *testing.T) {
	valid := []struct {
		name      string
		wantFam   string
		wantCPUs  int
		wantMemMB int
	}{
		{"custom-4-8192", "N1", 4, 8192},
		{"custom-8-32768-ext", "N1", 8, 32768},
		{"e2-custom-4-16384", "E2", 4, 16384},
		{"n2-custom-6-24576-ext", "N2", 6, 24576},
		{"n2d-custom-2-4096", "N2D", 2, 4096},
		{"e2-custom-micro-2048", "E2", 2, 2048},
		{"e2-custom-small-4096", "E2", 2, 4096},
		{"e2-custom-medium-8192", "E2", 2, 8192},
	}
	for _, tc := range valid {
		fam, cpus, mem, ok := ParseCustomMachineType(tc.name)
		if !ok || fam != tc.wantFam || cpus != tc.wantCPUs || mem != tc.wantMemMB {
			t.Errorf("ParseCustomMachineType(%q) = (%q, %d, %d, %v), want (%q, %d, %d, true)",
				tc.name, fam, cpus, mem, ok, tc.wantFam, tc.wantCPUs, tc.wantMemMB)
		}
	}

	for _, nonCustom := range []string{
		"",
		"e2-standard-2",
		"t2a-standard-8",
		"f1-micro",
		"custom-0-4096",
		"custom-4-0",
		"custom-abc-4096",
		"n2-custom-4-8192-bogus",
		"n2-custom-micro-2048",
	} {
		if _, _, _, ok := ParseCustomMachineType(nonCustom); ok {
			t.Errorf("ParseCustomMachineType(%q) unexpectedly succeeded", nonCustom)
		}
	}
}

func TestRegionQuotaFromComputeAndCPUMetricFor(t *testing.T) {
	reg := &compute.Region{
		Name: "us-central1",
		Quotas: []*compute.Quota{
			{Metric: "CPUS", Limit: 24, Usage: 4.5},
			{Metric: "T2A_CPUS", Limit: 16, Usage: 4},
			{Metric: "N2_CPUS", Limit: 8, Usage: 10}, // usage > limit clamps to 0
			{Metric: "C3_CPUS", Limit: 0, Usage: 0},
			{Metric: "IN_USE_ADDRESSES", Limit: 8, Usage: 2},
			{Metric: "SSD_TOTAL_GB", Limit: 500, Usage: 100},
		},
	}
	rq := RegionQuotaFromCompute(reg, []string{"us-central1-f", "us-central1-a"})
	if rq.Region != "us-central1" {
		t.Fatalf("Region = %q, want us-central1", rq.Region)
	}
	if !reflect.DeepEqual(rq.Zones, []string{"us-central1-a", "us-central1-f"}) {
		t.Fatalf("Zones = %v, want sorted [us-central1-a us-central1-f]", rq.Zones)
	}
	if rem, ok := rq.Remaining("CPUS"); !ok || rem != 19 {
		t.Fatalf("CPUS remaining = (%d, %v), want (19, true)", rem, ok)
	}
	if rem, ok := rq.Remaining("N2_CPUS"); !ok || rem != 0 {
		t.Fatalf("N2_CPUS remaining = (%d, %v), want (0, true)", rem, ok)
	}

	// Standard families: T2A uses T2A_CPUS, E2 falls back to CPUS when E2_CPUS absent,
	// C3 uses C3_CPUS even when Limit==0.
	if m, preempt, ok := rq.CPUMetricFor("T2A", false); !ok || preempt || m != "T2A_CPUS" {
		t.Fatalf("T2A standard = (%q, %v, %v), want (T2A_CPUS, false, true)", m, preempt, ok)
	}
	if m, preempt, ok := rq.CPUMetricFor("E2", false); !ok || preempt || m != "CPUS" {
		t.Fatalf("E2 standard without E2_CPUS = (%q, %v, %v), want (CPUS, false, true)", m, preempt, ok)
	}
	if m, preempt, ok := rq.CPUMetricFor("C3", false); !ok || preempt || m != "C3_CPUS" {
		t.Fatalf("C3 standard = (%q, %v, %v), want (C3_CPUS, false, true)", m, preempt, ok)
	}

	// Spot without PREEMPTIBLE_CPUS falls back to family / CPUS quota.
	if m, preempt, ok := rq.CPUMetricFor("T2A", true); !ok || preempt || m != "T2A_CPUS" {
		t.Fatalf("T2A spot fallback = (%q, %v, %v), want (T2A_CPUS, false, true)", m, preempt, ok)
	}

	// Clone independence + E2_CPUS + PREEMPTIBLE_CPUS.
	cl := rq.Clone()
	cl.Metrics["E2_CPUS"] = MetricQuota{Limit: 24, Remaining: 12}
	cl.Metrics["PREEMPTIBLE_CPUS"] = MetricQuota{Limit: 100, Remaining: 40}
	if _, exists := rq.Metrics["E2_CPUS"]; exists {
		t.Fatal("Clone mutation leaked into original RegionQuota")
	}
	if m, preempt, ok := cl.CPUMetricFor("E2", false); !ok || preempt || m != "E2_CPUS" {
		t.Fatalf("E2 standard with E2_CPUS = (%q, %v, %v), want (E2_CPUS, false, true)", m, preempt, ok)
	}
	if m, preempt, ok := cl.CPUMetricFor("E2", true); !ok || !preempt || m != "PREEMPTIBLE_CPUS" {
		t.Fatalf("E2 spot with PREEMPTIBLE_CPUS = (%q, %v, %v), want (PREEMPTIBLE_CPUS, true, true)", m, preempt, ok)
	}

	// Zero-limit PREEMPTIBLE_CPUS must fall back to regular CPU quota.
	cl.Metrics["PREEMPTIBLE_CPUS"] = MetricQuota{Limit: 0, Remaining: 0}
	if m, preempt, ok := cl.CPUMetricFor("E2", true); !ok || preempt || m != "E2_CPUS" {
		t.Fatalf("E2 spot with zero-limit PREEMPTIBLE_CPUS = (%q, %v, %v), want (E2_CPUS, false, true)", m, preempt, ok)
	}
}
