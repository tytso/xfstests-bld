package main

import (
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"thunk.org/gce-server/util/gcp"
	"thunk.org/gce-server/util/logging"
	"thunk.org/gce-server/util/server"

	"google.golang.org/api/compute/v1"
)

func TestParseDiskSpec(t *testing.T) {
	cases := []struct {
		spec       string
		defScratch int
		wantSSD    int
		wantDisk   int
	}{
		{"", 100, 100, 0},
		{"", 150, 150, 0},
		{"ssd/200", 100, 200, 0},
		{"pd-ssd/150GB", 100, 150, 0},
		{"regional/ssd/200", 100, 400, 0},
		{"regional/pd-extreme/1TB", 100, 2048, 0},
		{"zonal/ssd/80", 100, 80, 0},
		{"pd-standard/200", 100, 0, 200},
		{"balanced/150", 100, 0, 150},
		{"regional/balanced/100", 100, 0, 200},
		{"standard", 100, 0, 100},
		{"regional/ssd", 100, 200, 0},
		{"ssd/notanumber", 100, 100, 0},
	}
	for _, tc := range cases {
		gotSSD, gotDisk := parseDiskSpec(tc.spec, tc.defScratch)
		if gotSSD != tc.wantSSD || gotDisk != tc.wantDisk {
			t.Errorf("parseDiskSpec(%q, %d) = (%d, %d), want (%d, %d)",
				tc.spec, tc.defScratch, gotSSD, gotDisk, tc.wantSSD, tc.wantDisk)
		}
	}
}

func TestParseNoActionOutput(t *testing.T) {
	t.Run("StandardVM", func(t *testing.T) {
		out := `Using kernel gs://bkt/bzImage
Launching xfstests-ltm-probe using e2-standard-2...
Would execute:
	 gcloud --project proj compute instances create xfstests-ltm-probe --zone any --machine-type e2-standard-2 --network default --scopes https://www.googleapis.com/auth/cloud-platform --metadata ^ ^fstestcfg=ext4/4k fstestset=-g,quick fstestopt=aex gs_bucket=bkt --tags http-server,https-server --image-project xfstests-cloud --image-family xfstests-amd64
`
		req, err := parseNoActionOutput(out, 100)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := ResourceReq{
			MachineType: "e2-standard-2",
			CPUFamily:   "E2",
			SSDGB:       100,
			DiskGB:      defaultBootDiskGB,
		}
		if req != want {
			t.Fatalf("got %+v, want %+v", req, want)
		}
	})

	t.Run("DAXLocalSSDSpotAndRegionalDiskSpec", func(t *testing.T) {
		out := `Would execute:
	 gcloud --project proj compute instances create xfstests-ltm-probe --zone any --machine-type n1-standard-8 --network default --local-ssd interface=NVME --provisioning-model=SPOT --metadata ^ ^fstestcfg=ext4/dax kopt=memmap=11G!4G:memmap=11G!16G disk_spec=regional/ssd/200 --tags http-server
`
		req, err := parseNoActionOutput(out, 100)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := ResourceReq{
			MachineType: "n1-standard-8",
			CPUFamily:   "N1",
			SSDGB:       0, // local SSD replaces pd-ssd scratch disk
			DiskGB:      defaultBootDiskGB,
			LocalSSDGB:  localSSDPartitionGB,
			Spot:        true,
			Pmem:        true,
		}
		if req != want {
			t.Fatalf("got %+v, want %+v", req, want)
		}
	})

	t.Run("RegionalSSDDiskSpecAndFilestore", func(t *testing.T) {
		out := `Would execute:
	 gcloud --project proj compute instances create xfstests-ltm-probe --zone any --machine-type e2-standard-2 --network default --metadata ^ ^fstestcfg=nfs/filestore nfssrv=filestore disk_spec=regional/ssd/200 --tags http-server
`
		req, err := parseNoActionOutput(out, 100)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if req.SSDGB != 400 || req.DiskGB != defaultBootDiskGB || !req.Filestore {
			t.Fatalf("unexpected req: %+v", req)
		}
	})

	t.Run("StandardDiskSpecAndPTS", func(t *testing.T) {
		outStd := `Would execute:
	 gcloud --project proj compute instances create xfstests-ltm-probe --zone any --machine-type n2-standard-4 --network default --metadata ^ ^fstestcfg=ext4/4k disk_spec=pd-standard/250 --tags http-server
`
		reqStd, err := parseNoActionOutput(outStd, 100)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reqStd.SSDGB != 0 || reqStd.DiskGB != defaultBootDiskGB+250 || reqStd.CPUFamily != "N2" {
			t.Fatalf("unexpected pd-standard req: %+v", reqStd)
		}

		outPTS := `Would execute:
	 gcloud --project proj compute instances create xfstests-ltm-probe --zone any --machine-type n1-standard-16 --network default --metadata ^ ^cmd=pts pts_size=512 --tags http-server
`
		reqPTS, err := parseNoActionOutput(outPTS, 100)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reqPTS.SSDGB != 512 || reqPTS.MachineType != "n1-standard-16" {
			t.Fatalf("unexpected pts req: %+v", reqPTS)
		}
	})

	t.Run("Errors", func(t *testing.T) {
		if _, err := parseNoActionOutput("Could not find a machine\n", 100); err == nil {
			t.Fatal("expected error when gcloud instances create line is missing")
		}
		if _, err := parseNoActionOutput("gcloud compute instances create foo --zone us-central1-a\n", 100); err == nil {
			t.Fatal("expected error when --machine-type is missing")
		}
	})
}

func TestRealGceXfstestsNoActionProbe(t *testing.T) {
	// Locate repo root from test-appliance/files/usr/local/lib/gce-server/ltm
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	repoRoot := filepath.Clean(filepath.Join(wd, "..", "..", "..", "..", "..", "..", ".."))
	gceScript := filepath.Join(repoRoot, "run-fstests", "gce-xfstests")
	if _, err := os.Stat(gceScript); err != nil {
		t.Fatalf("expected run-fstests/gce-xfstests at %s: %v", gceScript, err)
	}

	fakeHome := t.TempDir()
	cfgDir := filepath.Join(fakeHome, ".config")
	cacheDir := filepath.Join(fakeHome, ".cache", "gce-xfstests")
	if err := os.MkdirAll(cfgDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Default GCE_ZONE is us-east1-b, which deliberately has NO t2a machines,
	// verifying that region-sharding probes ("--gce-zone any") still resolve
	// arm64 machine types while local-zone probes catch the absence in us-east1-b.
	gceCfg := strings.Join([]string{
		"GS_BUCKET=test-bucket",
		"GCE_PROJECT=test-proj",
		"GCE_ZONE=us-east1-b",
		"GCE_MIN_SCR_SIZE=100",
		"SKIP_GS_CONFIG_UPDATE=yes",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "gce-xfstests"), []byte(gceCfg), 0644); err != nil {
		t.Fatal(err)
	}

	// Cached machtype_file matching `gcloud compute machine-types list` format:
	// <name> <zone> <cpus> <memoryMB>
	machTypes := strings.Join([]string{
		"e2-standard-2 us-east1-b 2 8192",
		"e2-standard-4 us-east1-b 4 16384",
		"e2-highmem-4 us-east1-b 4 32768",
		"n1-standard-2 us-east1-b 2 7680",
		"n1-highmem-4 us-east1-b 4 26624",
		"n1-standard-8 us-east1-b 8 30720",
		"n2-standard-4 us-east1-b 4 16384",
		"e2-standard-2 us-central1-a 2 8192",
		"e2-highmem-4 us-central1-a 4 32768",
		"t2a-standard-2 us-central1-a 2 8192",
		"t2a-standard-4 us-central1-a 4 16384",
		"t2a-standard-8 us-central1-a 8 32768",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(cacheDir, "machtype_file"), []byte(machTypes), 0644); err != nil {
		t.Fatal(err)
	}

	origPath := gceXfstestsPath
	origEnv := gceXfstestsEnv
	gceXfstestsPath = gceScript
	gceXfstestsEnv = map[string]string{
		"HOME":            fakeHome,
		"GCE_XFSTESTS_DIR": filepath.Join(repoRoot, "run-fstests"),
	}
	t.Cleanup(func() {
		gceXfstestsPath = origPath
		gceXfstestsEnv = origEnv
	})

	probe := func(arch string, validArgs []string, cfg string, zone string) (ResourceReq, error) {
		s := &ShardScheduler{
			gsBucket:     "test-bucket",
			bucketSubdir: "results",
			gsKernel:     "gs://test-bucket/bzImage",
			arch:         arch,
			validArgs:    validArgs,
		}
		args := buildProbeArgs(s, cfg, zone)
		return probeConfigWithNoAction(args, 100)
	}

	// 1. Default amd64 normal vs DAX.
	req4k, err := probe("amd64", []string{"-g", "quick"}, "ext4/4k", "any")
	if err != nil {
		t.Fatalf("probe ext4/4k failed: %v", err)
	}
	if req4k.MachineType != "e2-standard-2" || req4k.Pmem || req4k.SSDGB != 100 {
		t.Fatalf("ext4/4k req = %+v, want e2-standard-2, Pmem=false, SSDGB=100", req4k)
	}

	reqDAX, err := probe("amd64", []string{"-g", "quick"}, "ext4/dax", "any")
	if err != nil {
		t.Fatalf("probe ext4/dax failed: %v", err)
	}
	if reqDAX.MachineType != "e2-highmem-4" || !reqDAX.Pmem || reqDAX.SSDGB != 100 {
		t.Fatalf("ext4/dax req = %+v, want e2-highmem-4, Pmem=true, SSDGB=100", reqDAX)
	}

	// 2. arm64 with --gce-zone any succeeds even when default GCE_ZONE (us-east1-b) has no t2a.
	reqArm, err := probe("arm64", []string{"-g", "quick"}, "ext4/4k", "any")
	if err != nil {
		t.Fatalf("probe arm64 ext4/4k with zone=any failed: %v", err)
	}
	if reqArm.MachineType != "t2a-standard-2" || reqArm.CPUFamily != "T2A" {
		t.Fatalf("arm64 ext4/4k req = %+v, want t2a-standard-2", reqArm)
	}

	reqArmDAX, err := probe("arm64", []string{"-g", "quick"}, "ext4/dax", "any")
	if err != nil {
		t.Fatalf("probe arm64 ext4/dax with zone=any failed: %v", err)
	}
	if reqArmDAX.MachineType != "t2a-standard-8" || !reqArmDAX.Pmem {
		t.Fatalf("arm64 ext4/dax req = %+v, want t2a-standard-8, Pmem=true", reqArmDAX)
	}

	// Local probe on us-east1-b for arm64 must fail cleanly because us-east1-b lacks t2a.
	if _, err := probe("arm64", []string{"-g", "quick"}, "ext4/4k", "us-east1-b"); err == nil {
		t.Fatal("expected arm64 local probe in us-east1-b to fail")
	}

	// 3. --local-ssd excludes e2-* and picks n1-* with 375 GB local SSD and 0 pd-ssd.
	reqLSSD, err := probe("amd64", []string{"--local-ssd", "-g", "quick"}, "ext4/4k", "any")
	if err != nil {
		t.Fatalf("probe --local-ssd ext4/4k failed: %v", err)
	}
	if reqLSSD.MachineType != "n1-standard-2" || reqLSSD.LocalSSDGB != 375 || reqLSSD.SSDGB != 0 {
		t.Fatalf("local-ssd ext4/4k req = %+v, want n1-standard-2, LocalSSDGB=375, SSDGB=0", reqLSSD)
	}

	reqLSSDDAX, err := probe("amd64", []string{"--local-ssd", "-g", "quick"}, "ext4/dax", "any")
	if err != nil {
		t.Fatalf("probe --local-ssd ext4/dax failed: %v", err)
	}
	if reqLSSDDAX.MachineType != "n1-standard-8" || reqLSSDDAX.LocalSSDGB != 375 || !reqLSSDDAX.Pmem {
		t.Fatalf("local-ssd ext4/dax req = %+v, want n1-standard-8, LocalSSDGB=375, Pmem=true", reqLSSDDAX)
	}

	// 4. User sizing flags (-n, -r, --machtype) are honored by gce-xfstests --no-action.
	reqSized, err := probe("amd64", []string{"-n", "4", "-r", "16g", "-g", "quick"}, "ext4/4k", "any")
	if err != nil {
		t.Fatalf("probe -n 4 -r 16g failed: %v", err)
	}
	if reqSized.MachineType != "e2-standard-4" {
		t.Fatalf("-n 4 -r 16g req = %+v, want e2-standard-4", reqSized)
	}

	reqMT, err := probe("amd64", []string{"--machtype", "n2-standard-4", "-n", "4", "-r", "8g", "-g", "quick"}, "ext4/4k", "any")
	if err != nil {
		t.Fatalf("probe --machtype n2-standard-4 failed: %v", err)
	}
	if reqMT.MachineType != "n2-standard-4" || reqMT.CPUFamily != "N2" || reqMT.Pmem {
		t.Fatalf("--machtype n2-standard-4 req = %+v", reqMT)
	}

	// 5. --gce-disk-spec and --spot.
	reqSpotDisk, err := probe("amd64", []string{"--spot", "--gce-disk-spec", "regional/ssd/200", "-g", "quick"}, "ext4/4k", "any")
	if err != nil {
		t.Fatalf("probe --spot regional/ssd/200 failed: %v", err)
	}
	if !reqSpotDisk.Spot || reqSpotDisk.SSDGB != 400 {
		t.Fatalf("--spot regional/ssd/200 req = %+v, want Spot=true, SSDGB=400", reqSpotDisk)
	}

	reqStdDisk, err := probe("amd64", []string{"--gce-disk-spec", "pd-standard/200", "-g", "quick"}, "ext4/4k", "any")
	if err != nil {
		t.Fatalf("probe pd-standard/200 failed: %v", err)
	}
	if reqStdDisk.SSDGB != 0 || reqStdDisk.DiskGB != defaultBootDiskGB+200 {
		t.Fatalf("pd-standard/200 req = %+v, want SSDGB=0, DiskGB=%d", reqStdDisk, defaultBootDiskGB+200)
	}
}

func makeRegionQuota(region string, zones []string, metrics map[string]int) *gcp.RegionQuota {
	m := make(map[string]gcp.MetricQuota, len(metrics))
	for k, v := range metrics {
		m[k] = gcp.MetricQuota{Limit: v, Remaining: v}
	}
	return &gcp.RegionQuota{
		Region:  region,
		Zones:   zones,
		Metrics: m,
	}
}

func e2Std2Req() ResourceReq {
	return ResourceReq{
		MachineType: "e2-standard-2",
		CPUFamily:   "E2",
		CPUs:        2,
		MemoryMB:    8192,
		SSDGB:       100,
		DiskGB:      10,
	}
}

func e2Highmem4DAXReq() ResourceReq {
	return ResourceReq{
		MachineType: "e2-highmem-4",
		CPUFamily:   "E2",
		CPUs:        4,
		MemoryMB:    32768,
		SSDGB:       100,
		DiskGB:      10,
		Pmem:        true,
	}
}

func TestPlanShardsHeterogeneousDAXAndFFD(t *testing.T) {
	// Fragmentation trap: 2 DAX (4 vCPUs each) + 1 normal (2 vCPUs) across
	// regions [4, 4, 2]. Full FFD places both 4-vCPU DAX shards into the two
	// 4-vCPU regions and the 2-vCPU normal shard into the 2-vCPU region.
	regions := []*gcp.RegionQuota{
		makeRegionQuota("us-central1", []string{"us-central1-a"}, map[string]int{
			"CPUS": 4, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
		makeRegionQuota("us-east1", []string{"us-east1-b"}, map[string]int{
			"CPUS": 4, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
		makeRegionQuota("us-west1", []string{"us-west1-a"}, map[string]int{
			"CPUS": 2, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
	}
	allZones := map[string]bool{"us-central1-a": true, "us-east1-b": true, "us-west1-a": true}
	avail := map[string]map[string]bool{
		"e2-standard-2": allZones,
		"e2-highmem-4":  allZones,
	}
	specs := []ConfigSpec{
		{Config: "ext4/4k", Req: e2Std2Req()},
		{Config: "ext4/dax", Req: e2Highmem4DAXReq()},
		{Config: "xfs/dax", Req: e2Highmem4DAXReq()},
	}

	plans, err := planShards(specs, regions, nil, avail, "us", nil, 0, nil)
	if err != nil {
		t.Fatalf("planShards failed: %v", err)
	}
	if len(plans) != 3 {
		t.Fatalf("expected 3 separate shards, got %d: %+v", len(plans), plans)
	}
	if plans[0].Configs[0] != "ext4/dax" || plans[0].Zone != "us-central1-a" {
		t.Errorf("plan[0] = %+v, want ext4/dax in us-central1-a", plans[0])
	}
	if plans[1].Configs[0] != "xfs/dax" || plans[1].Zone != "us-east1-b" {
		t.Errorf("plan[1] = %+v, want xfs/dax in us-east1-b", plans[1])
	}
	if plans[2].Configs[0] != "ext4/4k" || plans[2].Zone != "us-west1-a" {
		t.Errorf("plan[2] = %+v, want ext4/4k in us-west1-a", plans[2])
	}

	// Regression for DAX under-counting: 2 DAX configs (4 vCPUs each) in a
	// region with only 6 CPUs must merge into 1 shard (4 vCPUs), not launch 2.
	smallRegion := []*gcp.RegionQuota{
		makeRegionQuota("us-central1", []string{"us-central1-a"}, map[string]int{
			"CPUS": 6, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
	}
	daxOnly := []ConfigSpec{
		{Config: "ext4/dax", Req: e2Highmem4DAXReq()},
		{Config: "xfs/dax", Req: e2Highmem4DAXReq()},
	}
	plans2, err := planShards(daxOnly, smallRegion, nil, avail, "us", nil, 0, nil)
	if err != nil {
		t.Fatalf("planShards DAX merge failed: %v", err)
	}
	if len(plans2) != 1 || !reflect.DeepEqual(plans2[0].Configs, []string{"ext4/dax", "xfs/dax"}) {
		t.Fatalf("expected 1 merged DAX shard, got %+v", plans2)
	}
}

func TestPlanShardsTightQuotaMergesOnlySameRequirement(t *testing.T) {
	// 8 CPUs total: 2 DAX (4 vCPUs each) + 4 normal (2 vCPUs each).
	// Naive FFD would spend all 8 CPUs on the 2 DAX shards and starve normal.
	// Two-phase FFD guarantees 1 DAX shard (4 CPUs, 2 configs) + 2 normal shards
	// (2+2 CPUs, 2 configs each), never mixing DAX with normal.
	regions := []*gcp.RegionQuota{
		makeRegionQuota("us-central1", []string{"us-central1-a", "us-central1-b"}, map[string]int{
			"CPUS": 8, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
	}
	avail := map[string]map[string]bool{
		"e2-standard-2": {"us-central1-a": true, "us-central1-b": true},
		"e2-highmem-4":  {"us-central1-a": true, "us-central1-b": true},
	}
	specs := []ConfigSpec{
		{Config: "ext4/4k", Req: e2Std2Req()},
		{Config: "ext4/1k", Req: e2Std2Req()},
		{Config: "ext4/ext3", Req: e2Std2Req()},
		{Config: "ext4/nojournal", Req: e2Std2Req()},
		{Config: "ext4/dax", Req: e2Highmem4DAXReq()},
		{Config: "xfs/dax", Req: e2Highmem4DAXReq()},
	}

	plans, err := planShards(specs, regions, nil, avail, "us", nil, 0, nil)
	if err != nil {
		t.Fatalf("planShards failed: %v", err)
	}
	if len(plans) != 3 {
		t.Fatalf("expected 3 shards (1 DAX + 2 normal), got %d: %+v", len(plans), plans)
	}
	if !plans[0].Req.Pmem || !reflect.DeepEqual(plans[0].Configs, []string{"ext4/dax", "xfs/dax"}) {
		t.Errorf("plan[0] should be merged DAX shard, got %+v", plans[0])
	}
	if plans[1].Req.Pmem || plans[2].Req.Pmem {
		t.Errorf("normal shards must not have Pmem=true: %+v", plans[1:])
	}
	gotNormal := append(append([]string(nil), plans[1].Configs...), plans[2].Configs...)
	if len(plans[1].Configs) != 2 || len(plans[2].Configs) != 2 || len(gotNormal) != 4 {
		t.Errorf("expected normal configs split 2+2 across 2 shards, got %v and %v", plans[1].Configs, plans[2].Configs)
	}
	// Verify multi-zone spreading within us-central1.
	if plans[1].Zone == plans[2].Zone {
		t.Errorf("expected normal shards in us-central1 to spread across zones, both got %s", plans[1].Zone)
	}

	// Same machine type (e2-highmem-4) but Pmem=false vs Pmem=true must NOT merge!
	nonPmem4 := e2Highmem4DAXReq()
	nonPmem4.Pmem = false
	mixedPmem := []ConfigSpec{
		{Config: "ext4/4k", Req: nonPmem4},
		{Config: "ext4/dax", Req: e2Highmem4DAXReq()},
	}
	only4CPU := []*gcp.RegionQuota{
		makeRegionQuota("us-central1", []string{"us-central1-a"}, map[string]int{
			"CPUS": 4, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
	}
	if _, err := planShards(mixedPmem, only4CPU, nil, avail, "us", nil, 0, nil); err == nil {
		t.Fatal("expected error when 4 CPUs cannot host both pmem and non-pmem shards without merging across requirements")
	}
}

func TestPlanShardsPerFamilyQuotasArm64ZoneFilterAndGlobalCap(t *testing.T) {
	t2a2 := ResourceReq{
		MachineType: "t2a-standard-2",
		CPUFamily:   "T2A",
		CPUs:        2,
		MemoryMB:    8192,
		SSDGB:       100,
		DiskGB:      10,
	}
	t2a8 := ResourceReq{
		MachineType: "t2a-standard-8",
		CPUFamily:   "T2A",
		CPUs:        8,
		MemoryMB:    32768,
		SSDGB:       100,
		DiskGB:      10,
		Pmem:        true,
	}

	regions := []*gcp.RegionQuota{
		// us-east1 has huge CPUS quota but NO t2a zones.
		makeRegionQuota("us-east1", []string{"us-east1-b", "us-east1-c"}, map[string]int{
			"CPUS": 100, "IN_USE_ADDRESSES": 20, "SSD_TOTAL_GB": 2000,
		}),
		// us-central1 has T2A_CPUS=10 and t2a only in -a and -b (NOT -c).
		makeRegionQuota("us-central1", []string{"us-central1-a", "us-central1-b", "us-central1-c"}, map[string]int{
			"CPUS": 100, "T2A_CPUS": 10, "IN_USE_ADDRESSES": 20, "SSD_TOTAL_GB": 2000,
		}),
		// europe-west4 is cross-continent overflow with T2A_CPUS=16.
		makeRegionQuota("europe-west4", []string{"europe-west4-a", "europe-west4-b"}, map[string]int{
			"CPUS": 100, "T2A_CPUS": 16, "IN_USE_ADDRESSES": 20, "SSD_TOTAL_GB": 2000,
		}),
		// asia-southeast1 has t2a zones, but T2A_CPUS limit is 0.
		makeRegionQuota("asia-southeast1", []string{"asia-southeast1-b"}, map[string]int{
			"CPUS": 100, "T2A_CPUS": 0, "IN_USE_ADDRESSES": 20, "SSD_TOTAL_GB": 2000,
		}),
	}
	t2aZones := map[string]bool{
		"us-central1-a":     true,
		"us-central1-b":     true,
		"europe-west4-a":    true,
		"europe-west4-b":    true,
		"asia-southeast1-b": true,
	}
	avail := map[string]map[string]bool{
		"t2a-standard-2": t2aZones,
		"t2a-standard-8": t2aZones,
	}
	specs := []ConfigSpec{
		{Config: "btrfs/4k", Req: t2a2},
		{Config: "ext4/4k", Req: t2a2},
		{Config: "ext4/dax", Req: t2a8},
	}

	plans, err := planShards(specs, regions, nil, avail, "us", nil, 0, nil)
	if err != nil {
		t.Fatalf("arm64 planShards failed: %v", err)
	}
	if len(plans) != 3 {
		t.Fatalf("expected 3 arm64 shards, got %d: %+v", len(plans), plans)
	}
	// ext4/dax (8 T2A_CPUS) -> us-central1-a; btrfs/4k (2 T2A_CPUS) -> us-central1-a (first t2a-2 in us-central1);
	// ext4/4k (2 T2A_CPUS) overflows to europe-west4-a because us-central1 T2A_CPUS is exhausted (8+2=10).
	if plans[0].Configs[0] != "ext4/dax" || plans[0].Region != "us-central1" {
		t.Errorf("plan[0] = %+v, want ext4/dax in us-central1", plans[0])
	}
	if plans[1].Region != "us-central1" {
		t.Errorf("plan[1] = %+v, want us-central1", plans[1])
	}
	if plans[2].Region != "europe-west4" {
		t.Errorf("plan[2] = %+v, want overflow to europe-west4", plans[2])
	}
	for _, p := range plans {
		if p.Zone == "us-central1-c" || p.Region == "us-east1" || p.Region == "asia-southeast1" {
			t.Errorf("shard placed in disallowed/zero-quota zone: %+v", p)
		}
	}

	// Global CPUS_ALL_REGIONS cap of 10 forces merging btrfs/4k + ext4/4k even
	// though europe-west4 has regional T2A_CPUS headroom.
	globalCap := map[string]gcp.MetricQuota{
		"CPUS_ALL_REGIONS": {Limit: 10, Remaining: 10},
	}
	plansGlobal, err := planShards(specs, regions, globalCap, avail, "us", nil, 0, nil)
	if err != nil {
		t.Fatalf("arm64 planShards with CPUS_ALL_REGIONS failed: %v", err)
	}
	if len(plansGlobal) != 2 {
		t.Fatalf("expected 2 shards under CPUS_ALL_REGIONS=10 (8+2), got %d: %+v", len(plansGlobal), plansGlobal)
	}

	// Spot VMs with dedicated PREEMPTIBLE_CPUS are NOT blocked by CPUS_ALL_REGIONS.
	spotT2A := t2a2
	spotT2A.Spot = true
	spotRegions := []*gcp.RegionQuota{
		makeRegionQuota("us-central1", []string{"us-central1-a"}, map[string]int{
			"T2A_CPUS": 0, "PREEMPTIBLE_CPUS": 8, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
	}
	spotSpecs := []ConfigSpec{
		{Config: "btrfs/4k", Req: spotT2A},
		{Config: "ext4/4k", Req: spotT2A},
	}
	zeroGlobal := map[string]gcp.MetricQuota{
		"CPUS_ALL_REGIONS": {Limit: 10, Remaining: 0},
	}
	spotPlans, err := planShards(spotSpecs, spotRegions, zeroGlobal, avail, "us", nil, 0, nil)
	if err != nil {
		t.Fatalf("spot planShards with dedicated PREEMPTIBLE_CPUS failed: %v", err)
	}
	if len(spotPlans) != 2 {
		t.Fatalf("expected 2 spot shards, got %d", len(spotPlans))
	}
}

func TestPlanShardsAvoidZonesDiskQuotasMaxShardsAndErrors(t *testing.T) {
	avoid := parseAvoidZones("# comment\n\n  us-central1-a \neurope-west4-a\n")
	if !avoid["us-central1-a"] || !avoid["europe-west4-a"] || len(avoid) != 2 {
		t.Fatalf("unexpected parseAvoidZones result: %v", avoid)
	}

	// Avoid list must apply to BOTH same-continent and cross-continent regions,
	// without disqualifying other non-avoided zones in the same region.
	regions := []*gcp.RegionQuota{
		makeRegionQuota("us-central1", []string{"us-central1-a", "us-central1-b"}, map[string]int{
			"E2_CPUS": 2, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
		makeRegionQuota("europe-west4", []string{"europe-west4-a", "europe-west4-b"}, map[string]int{
			"E2_CPUS": 4, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
	}
	avail := map[string]map[string]bool{
		"e2-standard-2": {
			"us-central1-a":  true,
			"us-central1-b":  true,
			"europe-west4-a": true,
			"europe-west4-b": true,
		},
	}
	specs := []ConfigSpec{
		{Config: "ext4/4k", Req: e2Std2Req()},
		{Config: "ext4/1k", Req: e2Std2Req()},
	}
	plans, err := planShards(specs, regions, nil, avail, "us", avoid, 0, nil)
	if err != nil {
		t.Fatalf("planShards with avoidZones failed: %v", err)
	}
	if len(plans) != 2 || plans[0].Zone != "us-central1-b" || plans[1].Zone != "europe-west4-b" {
		t.Fatalf("expected us-central1-b and europe-west4-b (skipping avoided -a zones), got %+v", plans)
	}

	// maxShards caps total shards (MinInt, never raising above quota).
	bigRegion := []*gcp.RegionQuota{
		makeRegionQuota("us-central1", []string{"us-central1-a"}, map[string]int{
			"CPUS": 64, "IN_USE_ADDRESSES": 32, "SSD_TOTAL_GB": 5000,
		}),
	}
	availBig := map[string]map[string]bool{
		"e2-standard-2": {"us-central1-a": true},
		"e2-highmem-4":  {"us-central1-a": true},
	}
	manySpecs := []ConfigSpec{
		{Config: "ext4/4k", Req: e2Std2Req()},
		{Config: "ext4/1k", Req: e2Std2Req()},
		{Config: "ext4/ext3", Req: e2Std2Req()},
		{Config: "ext4/adv", Req: e2Std2Req()},
		{Config: "ext4/dax", Req: e2Highmem4DAXReq()},
	}
	capped, err := planShards(manySpecs, bigRegion, nil, availBig, "us", nil, 3, nil)
	if err != nil {
		t.Fatalf("planShards with maxShards=3 failed: %v", err)
	}
	if len(capped) != 3 {
		t.Fatalf("expected exactly 3 shards with maxShards=3, got %d", len(capped))
	}

	// maxShards smaller than number of distinct requirement groups fails clearly.
	if _, err := planShards(manySpecs, bigRegion, nil, availBig, "us", nil, 1, nil); err == nil {
		t.Fatal("expected error when maxShards=1 < 2 requirement groups")
	}

	// SSD_TOTAL_GB bottleneck reported clearly.
	lowSSD := []*gcp.RegionQuota{
		makeRegionQuota("us-central1", []string{"us-central1-a"}, map[string]int{
			"CPUS": 24, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 50,
		}),
	}
	_, err = planShards([]ConfigSpec{{Config: "ext4/4k", Req: e2Std2Req()}}, lowSSD, nil, availBig, "us", nil, 0, nil)
	if err == nil || !strings.Contains(err.Error(), "SSD_TOTAL_GB") {
		t.Fatalf("expected SSD_TOTAL_GB error, got: %v", err)
	}

	// Unavailable machine type reported clearly.
	_, err = planShards([]ConfigSpec{{Config: "ext4/4k", Req: e2Std2Req()}}, bigRegion, nil, map[string]map[string]bool{}, "us", nil, 0, nil)
	if err == nil || !strings.Contains(err.Error(), "no available GCE zone supports machine type") {
		t.Fatalf("expected machine type availability error, got: %v", err)
	}
}

func TestNewShardWorkerPreservesSizingArgsAndMachineTypeInfo(t *testing.T) {
	dir := t.TempDir()
	log := logging.InitLogger(filepath.Join(dir, "run.log"))
	defer logging.CloseLog(log)

	sharder := &ShardScheduler{
		testID:       "sizing-test",
		gsBucket:     "bkt",
		gsKernel:     "gs://bkt/bzImage",
		bucketSubdir: "results",
		arch:         "amd64",
		validArgs:    []string{"-n", "4", "-r", "16g", "--machtype", "n2-standard-4", "-g", "quick"},
		log:          log,
		logDir:       dir + "/",
	}
	req := ResourceReq{
		MachineType: "n2-standard-4",
		CPUFamily:   "N2",
		CPUs:        4,
		MemoryMB:    16384,
		SSDGB:       100,
		DiskGB:      10,
	}
	shard := NewShardWorker(sharder, "aa", "ext4/4k", "us-central1-a", req)

	joined := strings.Join(shard.args, " ")
	for _, want := range []string{"-n 4", "-r 16g", "--machtype n2-standard-4", "--gce-zone us-central1-a", "-c ext4/4k"} {
		if !strings.Contains(joined, want) {
			t.Errorf("shard.args missing %q: %s", want, joined)
		}
	}
	info := shard.Info()
	if info.MachineType != "n2-standard-4" || info.Zone != "us-central1-a" {
		t.Errorf("unexpected shard.Info(): %+v", info)
	}
}

type fakeShardingGCE struct {
	mtInfos      map[string]*gcp.MachineTypeInfo
	regions      []*gcp.RegionQuota
	globalQuotas map[string]gcp.MetricQuota
}

func (f *fakeShardingGCE) GetMachineTypes(_ string, names []string) (map[string]*gcp.MachineTypeInfo, error) {
	out := make(map[string]*gcp.MachineTypeInfo, len(names))
	for _, n := range names {
		if info, ok := f.mtInfos[n]; ok {
			out[n] = info
		}
	}
	return out, nil
}

func (f *fakeShardingGCE) GetMachineTypesInZone(_ string, zone string, names []string) (map[string]*gcp.MachineTypeInfo, error) {
	out := make(map[string]*gcp.MachineTypeInfo, len(names))
	for _, n := range names {
		if info, ok := f.mtInfos[n]; ok && info.Zones[zone] {
			out[n] = &gcp.MachineTypeInfo{
				Name:     info.Name,
				Family:   info.Family,
				CPUs:     info.CPUs,
				MemoryMB: info.MemoryMB,
				Zones:    map[string]bool{zone: true},
			}
		}
	}
	return out, nil
}

func (f *fakeShardingGCE) GetAllRegionsQuota(_ string) ([]*gcp.RegionQuota, error) {
	out := make([]*gcp.RegionQuota, len(f.regions))
	for i, rq := range f.regions {
		out[i] = rq.Clone()
	}
	return out, nil
}

func (f *fakeShardingGCE) GetRegionQuota(_ string, region string) (*gcp.RegionQuota, error) {
	for _, rq := range f.regions {
		if rq.Region == region {
			return rq.Clone(), nil
		}
	}
	return nil, nil
}

func (f *fakeShardingGCE) GetProjectQuotas(_ string) (map[string]gcp.MetricQuota, error) {
	return f.globalQuotas, nil
}

func TestPlanShardsMaxShardsEdgeCases(t *testing.T) {
	twoRegions := []*gcp.RegionQuota{
		makeRegionQuota("us-central1", []string{"us-central1-a", "us-central1-b"}, map[string]int{
			"E2_CPUS": 16, "IN_USE_ADDRESSES": 16, "SSD_TOTAL_GB": 5000,
		}),
		makeRegionQuota("us-east1", []string{"us-east1-b"}, map[string]int{
			"E2_CPUS": 16, "IN_USE_ADDRESSES": 16, "SSD_TOTAL_GB": 5000,
		}),
	}
	avail := map[string]map[string]bool{
		"e2-standard-2": {
			"us-central1-a": true,
			"us-central1-b": true,
			"us-east1-b":    true,
		},
	}
	sixSpecs := []ConfigSpec{
		{Config: "ext4/4k", Req: e2Std2Req()},
		{Config: "ext4/1k", Req: e2Std2Req()},
		{Config: "ext4/ext3", Req: e2Std2Req()},
		{Config: "ext4/nojournal", Req: e2Std2Req()},
		{Config: "ext4/adv", Req: e2Std2Req()},
		{Config: "ext4/encrypt", Req: e2Std2Req()},
	}

	// Multi-region cap: 6 configs across 2 regions capped at maxShards=3.
	plans, err := planShards(sixSpecs, twoRegions, nil, avail, "us", nil, 3, nil)
	if err != nil {
		t.Fatalf("planShards multi-region maxShards=3 failed: %v", err)
	}
	if len(plans) != 3 {
		t.Fatalf("expected 3 shards across regions, got %d", len(plans))
	}
	seen := make(map[string]int)
	for _, p := range plans {
		if len(p.Configs) != 2 {
			t.Fatalf("expected 2 configs per shard, got %v", p.Configs)
		}
		for _, cfg := range p.Configs {
			seen[cfg]++
		}
	}
	if len(seen) != len(sixSpecs) {
		t.Fatalf("expected all %d configs scheduled, got %v", len(sixSpecs), seen)
	}

	// maxShards=1 merges all homogeneous configs onto a single shard in order.
	oneShard, err := planShards(sixSpecs, twoRegions, nil, avail, "us", nil, 1, nil)
	if err != nil {
		t.Fatalf("planShards maxShards=1 failed: %v", err)
	}
	if len(oneShard) != 1 {
		t.Fatalf("expected 1 shard with maxShards=1, got %d", len(oneShard))
	}
	wantOrder := []string{"ext4/4k", "ext4/1k", "ext4/ext3", "ext4/nojournal", "ext4/adv", "ext4/encrypt"}
	if !reflect.DeepEqual(oneShard[0].Configs, wantOrder) {
		t.Fatalf("maxShards=1 configs = %v, want %v", oneShard[0].Configs, wantOrder)
	}

	// maxShards larger than len(specs) creates len(specs) shards (no empty shards).
	cappedBySpecs, err := planShards(sixSpecs[:3], twoRegions, nil, avail, "us", nil, 10, nil)
	if err != nil {
		t.Fatalf("planShards maxShards=10 failed: %v", err)
	}
	if len(cappedBySpecs) != 3 {
		t.Fatalf("expected 3 shards when maxShards=10 > 3 configs, got %d", len(cappedBySpecs))
	}

	// maxShards larger than available quota never exceeds quota.
	tightQuota := []*gcp.RegionQuota{
		makeRegionQuota("us-central1", []string{"us-central1-a"}, map[string]int{
			"E2_CPUS": 4, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
	}
	cappedByQuota, err := planShards(sixSpecs, tightQuota, nil, avail, "us", nil, 10, nil)
	if err != nil {
		t.Fatalf("planShards maxShards=10 with tight quota failed: %v", err)
	}
	if len(cappedByQuota) != 2 {
		t.Fatalf("expected quota to cap shards at 2 despite maxShards=10, got %d", len(cappedByQuota))
	}
}

func TestInitShardingRespectsMaxShards(t *testing.T) {
	stubDir := t.TempDir()
	stubScript := filepath.Join(stubDir, "fake-gce-xfstests")
	scriptBody := `#!/bin/bash
cfg=""
while test $# -gt 0; do
    if test "$1" = "-c"; then
        cfg="$2"
        shift 2
        continue
    fi
    shift
done
if test "$cfg" = "ext4/dax"; then
    echo "Would execute:"
    echo "	 gcloud --project proj compute instances create xfstests-ltm-probe --zone any --machine-type e2-highmem-4 --metadata ^ ^fstestcfg=ext4/dax kopt=memmap=11G!4G:memmap=11G!16G"
else
    echo "Would execute:"
    echo "	 gcloud --project proj compute instances create xfstests-ltm-probe --zone any --machine-type e2-standard-2 --metadata ^ ^fstestcfg=$cfg"
fi
`
	if err := os.WriteFile(stubScript, []byte(scriptBody), 0755); err != nil {
		t.Fatal(err)
	}

	origPath := gceXfstestsPath
	origAvoid := avoidZonesPath
	gceXfstestsPath = stubScript
	avoidZonesPath = filepath.Join(stubDir, "no-such-avoid-list")
	t.Cleanup(func() {
		gceXfstestsPath = origPath
		avoidZonesPath = origAvoid
	})

	fakeGCE := &fakeShardingGCE{
		mtInfos: map[string]*gcp.MachineTypeInfo{
			"e2-standard-2": {
				Name: "e2-standard-2", Family: "E2", CPUs: 2, MemoryMB: 8192,
				Zones: map[string]bool{"us-central1-a": true, "us-east1-b": true},
			},
			"e2-highmem-4": {
				Name: "e2-highmem-4", Family: "E2", CPUs: 4, MemoryMB: 32768,
				Zones: map[string]bool{"us-central1-a": true, "us-east1-b": true},
			},
		},
		regions: []*gcp.RegionQuota{
			makeRegionQuota("us-central1", []string{"us-central1-a"}, map[string]int{
				"E2_CPUS": 32, "IN_USE_ADDRESSES": 16, "SSD_TOTAL_GB": 5000,
			}),
			makeRegionQuota("us-east1", []string{"us-east1-b"}, map[string]int{
				"E2_CPUS": 32, "IN_USE_ADDRESSES": 16, "SSD_TOTAL_GB": 5000,
			}),
		},
	}

	makeSharder := func(configs []string, maxShards int) *ShardScheduler {
		dir := t.TempDir()
		log := logging.InitLogger(filepath.Join(dir, "run.log"))
		t.Cleanup(func() { logging.CloseLog(log) })
		return &ShardScheduler{
			testID:              "init-max-shards",
			projID:              "test-proj",
			zone:                "us-central1-a",
			region:              "us-central1",
			gsBucket:            "bkt",
			gsKernel:            "gs://bkt/bzImage",
			bucketSubdir:        "results",
			arch:                "amd64",
			maxShards:           maxShards,
			validArgs:           []string{"-g", "quick"},
			configs:             configs,
			gceShardingOverride: fakeGCE,
			quotaLedgerOverride: newQuotaLedger(),
			log:                 log,
			logDir:              dir + "/",
		}
	}

	configs4 := []string{"ext4/4k", "ext4/1k", "ext4/ext3", "ext4/nojournal"}
	for _, regionShard := range []bool{true, false} {
		s := makeSharder(configs4, 2)
		if err := s.initSharding(regionShard); err != nil {
			t.Fatalf("initSharding(regionShard=%v) with maxShards=2 failed: %v", regionShard, err)
		}
		if len(s.shards) != 2 {
			t.Fatalf("initSharding(regionShard=%v) created %d shards, want 2", regionShard, len(s.shards))
		}
		gotCfgs := make(map[string]int)
		for _, sh := range s.shards {
			if !regionShard && sh.zone != "us-central1-a" {
				t.Errorf("local sharding placed shard %s in %s, want us-central1-a", sh.shardID, sh.zone)
			}
			for _, cfg := range strings.Split(sh.config, ",") {
				gotCfgs[cfg]++
			}
			for _, arg := range sh.args {
				if strings.HasPrefix(arg, "--max-shards") {
					t.Errorf("shard %s args leaked --max-shards: %v", sh.shardID, sh.args)
				}
			}
		}
		if len(gotCfgs) != len(configs4) {
			t.Fatalf("expected all %d configs assigned, got %v", len(configs4), gotCfgs)
		}
	}

	// Heterogeneous configs with maxShards=1 must fail clearly.
	sHetero := makeSharder([]string{"ext4/4k", "ext4/dax"}, 1)
	err := sHetero.initSharding(true)
	if err == nil || !strings.Contains(err.Error(), "max_shards (1)") {
		t.Fatalf("expected max_shards rejection for heterogeneous configs, got: %v", err)
	}
}

func TestNewShardSchedulerAndMockMaxShardsValidation(t *testing.T) {
	resetSharderGlobals(t)

	for _, bad := range []int{0, -1, 1025} {
		v := bad
		testID := "bad-max-shards"
		if _, err := NewShardScheduler(server.TaskRequest{
			Options: &server.UserOptions{MaxShards: &v},
		}, testID); err == nil || !strings.Contains(err.Error(), "invalid max_shards") {
			t.Fatalf("NewShardScheduler(max_shards=%d) = %v, want invalid max_shards error", bad, err)
		}
		sharderLock.Lock()
		leaked := pendingSharders[testID]
		sharderLock.Unlock()
		if leaked {
			t.Fatalf("pendingSharders leaked %q after validation failure", testID)
		}

		if _, err := MockNewShardScheduler(server.TaskRequest{
			Options: &server.UserOptions{MaxShards: &v},
		}, testID); err == nil || !strings.Contains(err.Error(), "invalid max_shards") {
			t.Fatalf("MockNewShardScheduler(max_shards=%d) = %v, want invalid max_shards error", bad, err)
		}
	}

	good := 3
	mockSharder, err := MockNewShardScheduler(server.TaskRequest{
		Options: &server.UserOptions{MaxShards: &good},
	}, "good-max-shards")
	if err != nil {
		t.Fatalf("MockNewShardScheduler(max_shards=3) failed: %v", err)
	}
	if mockSharder.maxShards != 3 {
		t.Fatalf("mockSharder.maxShards = %d, want 3", mockSharder.maxShards)
	}
}

func TestQuotaLedgerTwoPhaseMaterializationAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 5, 18, 30, 0, 0, time.UTC)
	ledger := newQuotaLedger()
	ledger.nowFn = func() time.Time { return now }
	ledger.grace = 30 * time.Second

	regions := []*gcp.RegionQuota{
		makeRegionQuota("us-west8", []string{"us-west8-a", "us-west8-c"}, map[string]int{
			"E2_CPUS": 24, "IN_USE_ADDRESSES": 8, "INSTANCES": 8,
			"SSD_TOTAL_GB": 500, "DISKS_TOTAL_GB": 2000,
		}),
	}
	globalQuotas := map[string]gcp.MetricQuota{
		"CPUS_ALL_REGIONS": {Limit: 100, Remaining: 100},
	}

	req := e2Std2Req() // 2 CPUs, 100 GB SSD, 10 GB boot disk
	plans := []ShardPlan{
		{Configs: []string{"ext4/4k"}, Zone: "us-west8-a", Region: "us-west8", Req: req},
		{Configs: []string{"ext4/1k"}, Zone: "us-west8-c", Region: "us-west8", Req: req},
	}
	ids := ledger.Reserve(plans, regions)
	if len(ids) != 2 {
		t.Fatalf("expected 2 reservation IDs, got %d", len(ids))
	}

	// Phase 0: Both VM and deferred SSD quotas are pending.
	adjR, adjG, active := ledger.ApplyAndCount(regions, globalQuotas)
	if active["us-west8"] != 2 {
		t.Fatalf("active[us-west8] = %d, want 2", active["us-west8"])
	}
	if got := adjR[0].Metrics["E2_CPUS"].Remaining; got != 20 {
		t.Fatalf("pending E2_CPUS = %d, want 20", got)
	}
	if got := adjR[0].Metrics["IN_USE_ADDRESSES"].Remaining; got != 6 {
		t.Fatalf("pending IN_USE_ADDRESSES = %d, want 6", got)
	}
	if got := adjR[0].Metrics["DISKS_TOTAL_GB"].Remaining; got != 1980 {
		t.Fatalf("pending DISKS_TOTAL_GB = %d, want 1980", got)
	}
	if got := adjR[0].Metrics["SSD_TOTAL_GB"].Remaining; got != 300 {
		t.Fatalf("pending SSD_TOTAL_GB = %d, want 300", got)
	}
	if got := adjG["CPUS_ALL_REGIONS"].Remaining; got != 96 {
		t.Fatalf("pending CPUS_ALL_REGIONS = %d, want 96", got)
	}
	// Verify original regions slice was not mutated.
	if regions[0].Metrics["SSD_TOTAL_GB"].Remaining != 500 {
		t.Fatalf("ApplyAndCount mutated input RegionQuota")
	}

	// Phase 1: VMs materialize; deductions stay active during grace window.
	ledger.MarkVMMaterialized(ids[0])
	ledger.MarkVMMaterialized(ids[1])
	now = now.Add(15 * time.Second)
	adjR, adjG, _ = ledger.ApplyAndCount(regions, globalQuotas)
	if got := adjR[0].Metrics["E2_CPUS"].Remaining; got != 20 {
		t.Fatalf("within VM grace E2_CPUS = %d, want 20", got)
	}
	if got := adjR[0].Metrics["SSD_TOTAL_GB"].Remaining; got != 300 {
		t.Fatalf("within VM grace SSD_TOTAL_GB = %d, want 300", got)
	}

	// Calling MarkVMMaterialized again must NOT extend the grace window.
	ledger.MarkVMMaterialized(ids[0])
	ledger.MarkVMMaterialized(ids[1])

	// Past VM grace: VM quotas stop being deducted (no double-counting),
	// while deferred SSD scratch disks remain reserved and active count stays 2.
	now = now.Add(20 * time.Second)
	adjR, adjG, active = ledger.ApplyAndCount(regions, globalQuotas)
	if active["us-west8"] != 2 {
		t.Fatalf("after VM grace active[us-west8] = %d, want 2", active["us-west8"])
	}
	if got := adjR[0].Metrics["E2_CPUS"].Remaining; got != 24 {
		t.Fatalf("after VM grace E2_CPUS = %d, want 24 (no double-counting)", got)
	}
	if got := adjR[0].Metrics["DISKS_TOTAL_GB"].Remaining; got != 2000 {
		t.Fatalf("after VM grace DISKS_TOTAL_GB = %d, want 2000", got)
	}
	if got := adjG["CPUS_ALL_REGIONS"].Remaining; got != 100 {
		t.Fatalf("after VM grace CPUS_ALL_REGIONS = %d, want 100", got)
	}
	if got := adjR[0].Metrics["SSD_TOTAL_GB"].Remaining; got != 300 {
		t.Fatalf("before disk attach SSD_TOTAL_GB = %d, want 300", got)
	}

	// Phase 2: Scratch disks attach; deduction stays during grace then expires.
	ledger.MarkDiskMaterialized(ids[0])
	ledger.MarkDiskMaterialized(ids[1])
	now = now.Add(10 * time.Second)
	adjR, _, _ = ledger.ApplyAndCount(regions, globalQuotas)
	if got := adjR[0].Metrics["SSD_TOTAL_GB"].Remaining; got != 300 {
		t.Fatalf("within disk grace SSD_TOTAL_GB = %d, want 300", got)
	}
	now = now.Add(25 * time.Second)
	adjR, _, active = ledger.ApplyAndCount(regions, globalQuotas)
	if got := adjR[0].Metrics["SSD_TOTAL_GB"].Remaining; got != 500 {
		t.Fatalf("after disk grace SSD_TOTAL_GB = %d, want 500 (no double-counting)", got)
	}
	if active["us-west8"] != 2 {
		t.Fatalf("while still running active[us-west8] = %d, want 2", active["us-west8"])
	}

	// Release removes active counts immediately.
	ledger.Release(ids[0])
	ledger.Release(ids[1])
	_, _, active = ledger.ApplyAndCount(regions, globalQuotas)
	if active["us-west8"] != 0 {
		t.Fatalf("after Release active[us-west8] = %d, want 0", active["us-west8"])
	}
}

func TestQuotaLedgerNonSSDLocalSSDAndCrossRegionGlobalCPU(t *testing.T) {
	now := time.Date(2026, 12, 5, 18, 30, 0, 0, time.UTC)
	ledger := newQuotaLedger()
	ledger.nowFn = func() time.Time { return now }
	ledger.grace = 30 * time.Second

	regions := []*gcp.RegionQuota{
		makeRegionQuota("us-west8", []string{"us-west8-a"}, map[string]int{
			"E2_CPUS": 24, "N1_CPUS": 24, "IN_USE_ADDRESSES": 8,
			"DISKS_TOTAL_GB": 1000, "LOCAL_SSD_TOTAL_GB": 1500, "SSD_TOTAL_GB": 500,
		}),
	}
	globalQuotas := map[string]gcp.MetricQuota{
		"CPUS_ALL_REGIONS": {Limit: 20, Remaining: 20},
	}

	pdStdReq := ResourceReq{
		MachineType: "e2-standard-2", CPUFamily: "E2", CPUs: 2, MemoryMB: 8192,
		DiskGB: defaultBootDiskGB + 200, // 10 GB boot (VM phase) + 200 GB scratch (disk phase)
	}
	localSSDReq := ResourceReq{
		MachineType: "n1-standard-4", CPUFamily: "N1", CPUs: 4, MemoryMB: 15360,
		DiskGB: defaultBootDiskGB, LocalSSDGB: localSSDPartitionGB,
	}
	ids := ledger.Reserve([]ShardPlan{
		{Configs: []string{"ext4/4k"}, Zone: "us-west8-a", Region: "us-west8", Req: pdStdReq},
		{Configs: []string{"ext4/1k"}, Zone: "us-west8-a", Region: "us-west8", Req: localSSDReq},
	}, regions)

	// Immediately: boot(10)+scratch(200)+boot(10)=220 DISKS_TOTAL_GB, 375 LOCAL_SSD_TOTAL_GB.
	adjR, adjG, _ := ledger.ApplyAndCount(regions, globalQuotas)
	if got := adjR[0].Metrics["DISKS_TOTAL_GB"].Remaining; got != 780 {
		t.Fatalf("pending DISKS_TOTAL_GB = %d, want 780", got)
	}
	if got := adjR[0].Metrics["LOCAL_SSD_TOTAL_GB"].Remaining; got != 1125 {
		t.Fatalf("pending LOCAL_SSD_TOTAL_GB = %d, want 1125", got)
	}
	if got := adjG["CPUS_ALL_REGIONS"].Remaining; got != 14 {
		t.Fatalf("pending CPUS_ALL_REGIONS = %d, want 14", got)
	}

	// Local-only query for another region (us-central1) still deducts global CPUS_ALL_REGIONS.
	otherRegion := []*gcp.RegionQuota{
		makeRegionQuota("us-central1", []string{"us-central1-a"}, map[string]int{
			"E2_CPUS": 24, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
	}
	_, adjOtherG, _ := ledger.ApplyAndCount(otherRegion, globalQuotas)
	if got := adjOtherG["CPUS_ALL_REGIONS"].Remaining; got != 14 {
		t.Fatalf("cross-region CPUS_ALL_REGIONS = %d, want 14", got)
	}

	// After VM phase materializes + expires: local-SSD shard has no deferred disk,
	// while pd-standard shard still reserves its 200 GB deferred scratch disk.
	ledger.MarkVMMaterialized(ids[0])
	ledger.MarkVMMaterialized(ids[1])
	now = now.Add(35 * time.Second)
	adjR, _, _ = ledger.ApplyAndCount(regions, globalQuotas)
	if got := adjR[0].Metrics["LOCAL_SSD_TOTAL_GB"].Remaining; got != 1500 {
		t.Fatalf("after VM grace LOCAL_SSD_TOTAL_GB = %d, want 1500", got)
	}
	if got := adjR[0].Metrics["DISKS_TOTAL_GB"].Remaining; got != 800 {
		t.Fatalf("before pd-standard disk attach DISKS_TOTAL_GB = %d, want 800", got)
	}

	ledger.MarkDiskMaterialized(ids[0])
	now = now.Add(35 * time.Second)
	adjR, _, _ = ledger.ApplyAndCount(regions, globalQuotas)
	if got := adjR[0].Metrics["DISKS_TOTAL_GB"].Remaining; got != 1000 {
		t.Fatalf("after pd-standard disk grace DISKS_TOTAL_GB = %d, want 1000", got)
	}
}

func TestHasAttachedScratchDisk(t *testing.T) {
	if hasAttachedScratchDisk(nil) {
		t.Fatal("nil instance must return false")
	}
	bootAndLocal := &compute.Instance{
		Disks: []*compute.AttachedDisk{
			{Boot: true, Type: "PERSISTENT", DeviceName: "xfstests-boot"},
			{Boot: false, Type: "SCRATCH", DeviceName: "local-ssd-0"},
		},
	}
	if hasAttachedScratchDisk(bootAndLocal) {
		t.Fatal("boot + local SSD should not count as attached persistent scratch disk")
	}
	withScratch := &compute.Instance{
		Disks: []*compute.AttachedDisk{
			{Boot: true, Type: "PERSISTENT", DeviceName: "xfstests-boot"},
			{Boot: false, Type: "PERSISTENT", DeviceName: "scratch"},
		},
	}
	if !hasAttachedScratchDisk(withScratch) {
		t.Fatal("attached persistent scratch disk should return true")
	}
	withPTS := &compute.Instance{
		Disks: []*compute.AttachedDisk{
			{Boot: true, Type: "PERSISTENT", DeviceName: "xfstests-boot"},
			{Boot: false, DeviceName: "pts"},
		},
	}
	if !hasAttachedScratchDisk(withPTS) {
		t.Fatal("attached pts disk should return true")
	}
}

func TestConcurrentInitShardingRespectsDeferredSSDQuota(t *testing.T) {
	// Reproduces the ltm-auto-resume overcommit scenario: multiple concurrent
	// ShardSchedulers each requesting 2x 100 GB pd-ssd shards while GCE still
	// reports 0 GB SSD usage (because gce-setup-scratch runs minutes later).
	stubDir := t.TempDir()
	stubScript := filepath.Join(stubDir, "gce-xfstests-stub")
	stubContent := `#!/bin/bash
echo "Would execute:"
echo "  gcloud --project test-proj compute instances create xfstests-ltm-probe --zone any --machine-type e2-standard-2 --network default --metadata ^ ^fstestcfg=ext4/4k --tags http-server"
`
	if err := os.WriteFile(stubScript, []byte(stubContent), 0755); err != nil {
		t.Fatal(err)
	}
	origPath := gceXfstestsPath
	origAvoid := avoidZonesPath
	gceXfstestsPath = stubScript
	avoidZonesPath = filepath.Join(stubDir, "no-such-avoid-list")
	t.Cleanup(func() {
		gceXfstestsPath = origPath
		avoidZonesPath = origAvoid
	})

	fakeGCE := &fakeShardingGCE{
		mtInfos: map[string]*gcp.MachineTypeInfo{
			"e2-standard-2": {
				Name: "e2-standard-2", Family: "E2", CPUs: 2, MemoryMB: 8192,
				Zones: map[string]bool{
					"us-west8-a": true, "us-west8-c": true,
					"us-west4-a": true, "us-west4-b": true,
				},
			},
		},
		// Two regions with 500 GB SSD quota each => total capacity = 10 shards.
		// GCE keeps returning the full 500 GB remaining on every call.
		regions: []*gcp.RegionQuota{
			makeRegionQuota("us-west8", []string{"us-west8-a", "us-west8-c"}, map[string]int{
				"E2_CPUS": 24, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
			}),
			makeRegionQuota("us-west4", []string{"us-west4-a", "us-west4-b"}, map[string]int{
				"E2_CPUS": 24, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
			}),
		},
	}

	sharedLedger := newQuotaLedger()
	const numRuns = 5
	sharders := make([]*ShardScheduler, numRuns)
	errs := make([]error, numRuns)

	var wg sync.WaitGroup
	for i := 0; i < numRuns; i++ {
		dir := t.TempDir()
		log := logging.InitLogger(filepath.Join(dir, "run.log"))
		t.Cleanup(func() { logging.CloseLog(log) })
		sharders[i] = &ShardScheduler{
			testID:              "concurrent-" + string(rune('a'+i)),
			projID:              "test-proj",
			zone:                "us-west8-a",
			region:              "us-west8",
			gsBucket:            "bkt",
			gsKernel:            "gs://bkt/bzImage",
			bucketSubdir:        "results",
			arch:                "amd64",
			validArgs:           []string{"selftest/005"},
			configs:             []string{"ext4/1k", "ext4/4k"},
			gceShardingOverride: fakeGCE,
			quotaLedgerOverride: sharedLedger,
			log:                 log,
			logDir:              dir + "/",
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = sharders[idx].initSharding(true)
		}(i)
	}
	wg.Wait()

	perRegionSSD := make(map[string]int)
	totalShards := 0
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent run %d initSharding failed: %v", i, err)
		}
		for _, sh := range sharders[i].shards {
			reg := sh.zone[:strings.LastIndex(sh.zone, "-")]
			perRegionSSD[reg] += sh.req.SSDGB
			totalShards++
		}
	}
	if totalShards != 10 {
		t.Fatalf("totalShards = %d, want 10", totalShards)
	}
	for reg, ssd := range perRegionSSD {
		if ssd > 500 {
			t.Fatalf("region %s overcommitted: %d GB > 500 GB quota", reg, ssd)
		}
	}

	// A 6th concurrent run while all 10 shards are still pending must fail
	// cleanly with SSD_TOTAL_GB quota exhaustion rather than overcommitting.
	dir6 := t.TempDir()
	log6 := logging.InitLogger(filepath.Join(dir6, "run.log"))
	t.Cleanup(func() { logging.CloseLog(log6) })
	s6 := &ShardScheduler{
		testID:              "concurrent-overflow",
		projID:              "test-proj",
		zone:                "us-west8-a",
		region:              "us-west8",
		gsBucket:            "bkt",
		gsKernel:            "gs://bkt/bzImage",
		bucketSubdir:        "results",
		arch:                "amd64",
		validArgs:           []string{"selftest/005"},
		configs:             []string{"ext4/1k", "ext4/4k"},
		gceShardingOverride: fakeGCE,
		quotaLedgerOverride: sharedLedger,
		log:                 log6,
		logDir:              dir6 + "/",
	}
	if err := s6.initSharding(true); err == nil || !strings.Contains(err.Error(), "SSD_TOTAL_GB") {
		t.Fatalf("expected 6th concurrent run to fail on SSD_TOTAL_GB, got: %v", err)
	}

	// Releasing one earlier run frees 200 GB so the 6th run succeeds.
	sharders[0].releaseQuota()
	if err := s6.initSharding(true); err != nil {
		t.Fatalf("6th run should succeed after releasing earlier run: %v", err)
	}
	if len(s6.shards) != 2 {
		t.Fatalf("expected 2 shards after release, got %d", len(s6.shards))
	}
}

func TestQuotaAndLoadAwareRegionSpreading(t *testing.T) {
	req := e2Std2Req()
	specs := []ConfigSpec{
		{Config: "ext4/1k", Req: req},
		{Config: "ext4/4k", Req: req},
	}
	avail := map[string]map[string]bool{
		"e2-standard-2": {
			"us-central1-a": true,
			"us-east1-b":    true,
			"us-west8-a":    true,
		},
	}

	// 1. High-quota region (us-central1: 2000 GB SSD => cap=20) vs default-quota
	// region (us-west8: 500 GB SSD => cap=5) should be chosen ~4x more often
	// when both are idle.
	mixedRegions := []*gcp.RegionQuota{
		makeRegionQuota("us-west8", []string{"us-west8-a"}, map[string]int{
			"E2_CPUS": 48, "IN_USE_ADDRESSES": 30, "SSD_TOTAL_GB": 500,
		}),
		makeRegionQuota("us-central1", []string{"us-central1-a"}, map[string]int{
			"E2_CPUS": 48, "IN_USE_ADDRESSES": 30, "SSD_TOTAL_GB": 2000,
		}),
	}
	rng := rand.New(rand.NewSource(42))
	picks := make(map[string]int)
	const trials = 400
	for i := 0; i < trials; i++ {
		plans, err := planShardsWithSpread(specs, mixedRegions, nil, avail, "us", nil, 0, nil, rng.Shuffle, rng.Float64)
		if err != nil {
			t.Fatalf("planShardsWithSpread failed: %v", err)
		}
		picks[plans[0].Region]++
	}
	if picks["us-central1"] < 260 {
		t.Fatalf("expected high-quota us-central1 to dominate over 500GB us-west8 (~80%%), got picks=%v", picks)
	}

	// 2. When us-central1 already has 6 active shards (2000-600=1400 remaining,
	// cap=14, weight=14/7=2.0) while us-east1 is idle with 2000 GB (cap=20,
	// weight=20.0), us-east1 must strongly win (~10:1).
	loadedRegions := []*gcp.RegionQuota{
		makeRegionQuota("us-central1", []string{"us-central1-a"}, map[string]int{
			"E2_CPUS": 48, "IN_USE_ADDRESSES": 30, "SSD_TOTAL_GB": 1400,
		}),
		makeRegionQuota("us-east1", []string{"us-east1-b"}, map[string]int{
			"E2_CPUS": 48, "IN_USE_ADDRESSES": 30, "SSD_TOTAL_GB": 2000,
		}),
	}
	active := map[string]int{"us-central1": 6}
	rng2 := rand.New(rand.NewSource(7))
	picks2 := make(map[string]int)
	for i := 0; i < trials; i++ {
		plans, err := planShardsWithSpread(specs, loadedRegions, nil, avail, "us", nil, 0, active, rng2.Shuffle, rng2.Float64)
		if err != nil {
			t.Fatalf("planShardsWithSpread failed: %v", err)
		}
		picks2[plans[0].Region]++
	}
	if picks2["us-east1"] < 320 {
		t.Fatalf("expected idle us-east1 (weight 20) to strongly beat loaded us-central1 (weight 2), got picks=%v", picks2)
	}

	// 3. Uniform 500 GB regions: idle region (cap=5, active=0 => w=5.0) must
	// strongly beat a region with 2 in-flight shards (cap=3, active=2 => w=1.0).
	uniformRegions := []*gcp.RegionQuota{
		makeRegionQuota("us-west8", []string{"us-west8-a"}, map[string]int{
			"E2_CPUS": 20, "IN_USE_ADDRESSES": 6, "SSD_TOTAL_GB": 300,
		}),
		makeRegionQuota("us-east1", []string{"us-east1-b"}, map[string]int{
			"E2_CPUS": 24, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
	}
	rng3 := rand.New(rand.NewSource(99))
	picks3 := make(map[string]int)
	for i := 0; i < trials; i++ {
		plans, err := planShardsWithSpread(specs, uniformRegions, nil, avail, "us", nil, 0, map[string]int{"us-west8": 2}, rng3.Shuffle, rng3.Float64)
		if err != nil {
			t.Fatalf("planShardsWithSpread failed: %v", err)
		}
		picks3[plans[0].Region]++
	}
	if picks3["us-east1"] < 300 {
		t.Fatalf("expected idle 500GB region (w=5) to beat 2-shard 300GB region (w=1), got picks=%v", picks3)
	}
}
