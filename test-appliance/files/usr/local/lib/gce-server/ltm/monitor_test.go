package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"thunk.org/gce-server/util/gcp"
	"thunk.org/gce-server/util/logging"
	"thunk.org/gce-server/util/server"

	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
)

type fakeShardGCE struct {
	mu sync.Mutex

	instanceStatus string
	notFound       bool
	metadataItems  map[string]string
	disks          []*compute.AttachedDisk

	serialBase    int64
	serialBuf     []byte
	maxChunkBytes int

	resets         int
	starts         int
	deletes        int
	setMetaReasons []string
}

func newFakeShardGCE() *fakeShardGCE {
	return &fakeShardGCE{
		instanceStatus: "RUNNING",
		metadataItems:  make(map[string]string),
	}
}

func (f *fakeShardGCE) setStatusMeta(val string) {
	f.mu.Lock()
	f.metadataItems["status"] = val
	f.mu.Unlock()
}

func (f *fakeShardGCE) setMeta(key, val string) {
	f.mu.Lock()
	f.metadataItems[key] = val
	f.mu.Unlock()
}

func (f *fakeShardGCE) setInstanceStatus(status string) {
	f.mu.Lock()
	f.instanceStatus = status
	f.mu.Unlock()
}

func (f *fakeShardGCE) setNotFound(nf bool) {
	f.mu.Lock()
	f.notFound = nf
	f.mu.Unlock()
}

func (f *fakeShardGCE) appendSerial(s string) {
	f.mu.Lock()
	f.serialBuf = append(f.serialBuf, s...)
	f.mu.Unlock()
}

func (f *fakeShardGCE) dropSerialPrefix(n int64) {
	f.mu.Lock()
	if n > int64(len(f.serialBuf)) {
		n = int64(len(f.serialBuf))
	}
	f.serialBuf = append([]byte(nil), f.serialBuf[n:]...)
	f.serialBase += n
	f.mu.Unlock()
}

func (f *fakeShardGCE) resetSerialBuffer() {
	f.mu.Lock()
	f.serialBuf = nil
	f.serialBase = 0
	f.mu.Unlock()
}

func (f *fakeShardGCE) counts() (resets, starts, deletes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resets, f.starts, f.deletes
}

func (f *fakeShardGCE) setDisks(disks []*compute.AttachedDisk) {
	f.mu.Lock()
	f.disks = append([]*compute.AttachedDisk(nil), disks...)
	f.mu.Unlock()
}

func (f *fakeShardGCE) GetInstanceInfo(projID, zone, instance string) (*compute.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.notFound {
		return nil, &googleapi.Error{Code: http.StatusNotFound, Message: "not found"}
	}
	items := make([]*compute.MetadataItems, 0, len(f.metadataItems))
	for k, v := range f.metadataItems {
		val := v
		items = append(items, &compute.MetadataItems{Key: k, Value: &val})
	}
	return &compute.Instance{
		Status:   f.instanceStatus,
		Metadata: &compute.Metadata{Items: items},
		Disks:    append([]*compute.AttachedDisk(nil), f.disks...),
	}, nil
}

func (f *fakeShardGCE) GetSerialPortOutput(projID, zone, instance string, start int64) (*compute.SerialPortOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	end := f.serialBase + int64(len(f.serialBuf))
	if start < f.serialBase {
		start = f.serialBase
	}
	if start >= end {
		return &compute.SerialPortOutput{
			Start:    start,
			Next:     end,
			Contents: "",
		}, nil
	}
	avail := f.serialBuf[start-f.serialBase:]
	if f.maxChunkBytes > 0 && len(avail) > f.maxChunkBytes {
		avail = avail[:f.maxChunkBytes]
	}
	return &compute.SerialPortOutput{
		Start:    start,
		Next:     start + int64(len(avail)),
		Contents: string(avail),
	}, nil
}

func (f *fakeShardGCE) StartVM(projID, zone, instance string) error {
	f.mu.Lock()
	f.starts++
	f.mu.Unlock()
	return nil
}

func (f *fakeShardGCE) ResetVM(projID, zone, instance string) error {
	f.mu.Lock()
	f.resets++
	f.mu.Unlock()
	return nil
}

func (f *fakeShardGCE) SetMetadata(projID, zone, instance string, metadata *compute.Metadata) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if metadata != nil {
		for _, item := range metadata.Items {
			if item != nil && item.Key == "shutdown_reason" && item.Value != nil {
				f.setMetaReasons = append(f.setMetaReasons, *item.Value)
			}
		}
	}
	return nil
}

func (f *fakeShardGCE) SetDiskAutoDelete(projID, zone, instance, deviceName string, autoDelete bool) error {
	return nil
}

func (f *fakeShardGCE) DeleteInstance(projID, zone, instance string) error {
	f.mu.Lock()
	f.deletes++
	f.mu.Unlock()
	return nil
}

func (f *fakeShardGCE) GetFileNames(prefix string) ([]string, error) {
	return nil, nil
}

func (f *fakeShardGCE) DeleteFiles(prefix string) (int, error) {
	return 0, nil
}

func newTestMonitorHarness(t *testing.T, cfg string, objects map[string][]byte, opts func(*ShardScheduler)) (*ShardScheduler, *ShardWorker, *fakeShardGCE, *monitorState, time.Time) {
	t.Helper()
	origSettle := metadataSettleDelay
	metadataSettleDelay = 0
	t.Cleanup(func() { metadataSettleDelay = origSettle })

	dir := t.TempDir()
	log := logging.InitLogger(filepath.Join(dir, "run.log"))
	t.Cleanup(func() { logging.CloseLog(log) })

	var store *TestTimeStore
	if objects != nil {
		store = NewTestTimeStore(newFakeObjectReader(objects), log)
	}

	t0 := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
	sharder := &ShardScheduler{
		testID:         "mon-test",
		projID:         "test-proj",
		origCmd:        "gce-xfstests ltm -c " + cfg + " -g quick",
		kernelVersion:  "6.14.0",
		monitorTimeout: defaultMonitorTimeout,
		stallGate:      defaultStallGate,
		testTimes:      store,
		log:            log,
		logDir:         dir + "/",
		aggDir:         filepath.Join(dir, "agg") + "/",
	}
	if opts != nil {
		opts(sharder)
	}

	gce := newFakeShardGCE()
	shard := &ShardWorker{
		sharder:          sharder,
		gceOverride:      gce,
		shardID:          "aa",
		name:             "xfstests-ltm-mon-test-aa",
		zone:             "us-central1-f",
		config:           cfg,
		vmStatus:         "launching",
		vmtestStart:      t0,
		testResult:       server.DefaultResult,
		serialOutputPath: filepath.Join(dir, "aa.serial"),
		log:              log.WithField("shardID", "aa"),
	}
	sharder.shards = []*ShardWorker{shard}
	state := &monitorState{monitorStart: t0}
	return sharder, shard, gce, state, t0
}

func evStatusLine(cfg, flavor, display string) string {
	if cfg == "" {
		cfg = "-"
	}
	if flavor == "" {
		flavor = "-"
	}
	return fmt.Sprintf("GCE-XFSTESTS-EVENT: v1 kind=status ts=1764424800 cfg=%s flavor=%s | %s\n", cfg, flavor, display)
}

func evTestLine(cfg, flavor, testName, progress, display string) string {
	if cfg == "" {
		cfg = "-"
	}
	if flavor == "" {
		flavor = "-"
	}
	if progress == "" {
		progress = "--%"
	}
	return fmt.Sprintf("GCE-XFSTESTS-EVENT: v1 kind=test ts=1764424800 cfg=%s flavor=%s test=%s progress=%s | %s\n",
		cfg, flavor, testName, progress, display)
}

func TestMonitorSerialEventsUnthrottledAndNoMetadataPingPong(t *testing.T) {
	objs := map[string][]byte{
		"test-times/ext4.4k": []byte("generic/001 3.25\ngeneric/002 5.00\ngeneric/003 10.00\n"),
	}
	_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, nil)

	// Metadata stays stuck on generic/001 while serial advances through 001 -> 002 -> 003.
	gce.setStatusMeta("14:01 ext4/4k 10% generic/001")
	gce.appendSerial(evStatusLine("", "", "14:00 disk setup"))
	gce.appendSerial(evTestLine("ext4/4k", "", "generic/001", "10%", "14:01 ext4/4k 10% generic/001"))
	gce.appendSerial(evTestLine("ext4/4k", "", "generic/002", "20%", "14:01 ext4/4k 20% generic/002"))
	gce.appendSerial(evTestLine("ext4/4k", "", "generic/003", "30%", "14:01 ext4/4k 30% generic/003"))

	t1 := t0.Add(1 * time.Minute)
	if done := shard.monitorStep(state, t1); done {
		t.Fatal("unexpected monitor exit on tick 1")
	}

	info := shard.Info()
	if info.Status != "14:01 ext4/4k 30% generic/003" {
		t.Fatalf("status = %q, want generic/003", info.Status)
	}
	if info.Percent != 30 {
		t.Fatalf("percent = %d, want 30", info.Percent)
	}
	if info.Timeout != "5m0s (exact)" {
		t.Fatalf("timeout = %q, want %q", info.Timeout, "5m0s (exact)")
	}

	// On next tick (t1+2m), lagging metadata updates to generic/002: must NOT
	// clobber generic/003 or reset vmtestStart!
	gce.setStatusMeta("14:01 ext4/4k 20% generic/002")
	t2 := t1.Add(2 * time.Minute)
	if done := shard.monitorStep(state, t2); done {
		t.Fatal("unexpected monitor exit on tick 2")
	}
	if got := shard.getStatus(); got != "14:01 ext4/4k 30% generic/003" {
		t.Fatalf("stale metadata clobbered status to %q", got)
	}
	if !shard.getStart().Equal(t1) {
		t.Fatalf("stale metadata reset vmtestStart to %v, want %v", shard.getStart(), t1)
	}

	// Same test running consecutively (-C 2 / -L 4) resets timer cleanly.
	t3 := t1.Add(4 * time.Minute)
	gce.appendSerial(evTestLine("ext4/4k", "", "generic/003", "60%", "14:05 ext4/4k 60% generic/003"))
	if done := shard.monitorStep(state, t3); done {
		t.Fatal("unexpected monitor exit on repeat test")
	}
	if !shard.getStart().Equal(t3) {
		t.Fatalf("repeat test did not reset vmtestStart: got %v, want %v", shard.getStart(), t3)
	}

	// Advance 4m past t3 (8m since t1): must still NOT reset.
	if done := shard.monitorStep(state, t3.Add(4*time.Minute)); done {
		t.Fatal("unexpected monitor exit within second repeat window")
	}
	if resets, _, _ := gce.counts(); resets != 0 {
		t.Fatalf("expected 0 resets during repeat test, got %d", resets)
	}

	// Advance past 5m from t3 -> must reset now!
	if done := shard.monitorStep(state, t3.Add(5*time.Minute+30*time.Second)); done {
		t.Fatal("unexpected monitor exit on first timeout reset")
	}
	if resets, _, _ := gce.counts(); resets != 1 {
		t.Fatalf("expected 1 reset after 5m30s hang, got %d", resets)
	}
}

func TestMonitorOldApplianceFallbackWithoutPingPong(t *testing.T) {
	objs := map[string][]byte{
		"test-times/ext4.4k":       []byte("generic/002 5.00\n"),
		"test-times/ext4.4k.kasan": []byte("generic/002 180.00\n"), // 4*180+120 = 14m
	}
	sharder, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, func(s *ShardScheduler) {
		s.kernelVersion = unknownKernelVersion
	})

	// Old appliance: metadata reports generic/001 and kernel_version with -kasan.
	gce.setStatusMeta("14:01 ext4/4k 10% generic/001")
	gce.setMeta("kernel_version", "Linux xfstests-aa 6.14.0-kasan #1 SMP x86_64 GNU/Linux")
	t1 := t0.Add(1 * time.Minute)
	if done := shard.monitorStep(state, t1); done {
		t.Fatal("unexpected exit on tick 1")
	}
	if sharder.getKernelVersion() != "6.14.0-kasan" {
		t.Fatalf("kernelVersion = %q, want 6.14.0-kasan", sharder.getKernelVersion())
	}
	if sharder.getInferredFlavor() != "kasan" {
		t.Fatalf("inferredFlavor = %q, want kasan", sharder.getInferredFlavor())
	}

	// kmsg advances to generic/002 while metadata remains stuck on generic/001.
	t2 := t1.Add(30 * time.Second)
	gce.appendSerial("[   42.123456] run fstests generic/002 at 2026-11-29 14:01:30\n")
	if done := shard.monitorStep(state, t2); done {
		t.Fatal("unexpected exit on kmsg tick")
	}
	if info := shard.Info(); info.Timeout != "14m0s (exact:kasan)" {
		t.Fatalf("timeout = %q, want %q", info.Timeout, "14m0s (exact:kasan)")
	}

	// Next tick: unchanged metadata must NOT clobber generic/002 or reset timer.
	t3 := t2.Add(5 * time.Minute)
	if done := shard.monitorStep(state, t3); done {
		t.Fatal("unexpected exit on unchanged metadata tick")
	}
	if !strings.Contains(shard.getStatus(), "generic/002") {
		t.Fatalf("status regressed to %q", shard.getStatus())
	}
	if !shard.getStart().Equal(t2) {
		t.Fatalf("vmtestStart regressed to %v, want %v", shard.getStart(), t2)
	}

	// Lagging metadata finally catches up to generic/002 (20%): updates progress
	// without resetting vmtestStart!
	gce.setStatusMeta("14:02 ext4/4k 20% generic/002")
	t4 := t2.Add(10 * time.Minute)
	if done := shard.monitorStep(state, t4); done {
		t.Fatal("unexpected exit on lagging metadata tick")
	}
	if shard.Info().Percent != 20 {
		t.Fatalf("percent = %d, want 20", shard.Info().Percent)
	}
	if !shard.getStart().Equal(t2) {
		t.Fatalf("lagging metadata for same kmsg test reset vmtestStart to %v, want %v", shard.getStart(), t2)
	}

	// At t2 + 14m30s (> 14m kasan timeout), ResetVM fires.
	if done := shard.monitorStep(state, t2.Add(14*time.Minute+30*time.Second)); done {
		t.Fatal("unexpected exit on reset tick")
	}
	if resets, _, _ := gce.counts(); resets != 1 {
		t.Fatalf("expected 1 reset at 14m30s, got %d", resets)
	}
}

func TestMonitorRuntimeFlavorLazyLoad(t *testing.T) {
	objs := map[string][]byte{
		"test-times/ext4.4k":               []byte("generic/224 10.00\n"),
		"test-times/ext4.4k.kasan+lockdep": []byte("generic/224 180.00\n"), // 4*180+120 = 14m
	}
	_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, nil)

	// Unknown pre-boot flavor (""), then runtime serial reports flavor=kasan+lockdep.
	gce.appendSerial(evTestLine("ext4/4k", "kasan+lockdep", "generic/224", "50%", "14:01 ext4/4k 50% generic/224"))
	t1 := t0.Add(1 * time.Minute)
	shard.monitorStep(state, t1)

	if info := shard.Info(); info.Timeout != "14m0s (exact:kasan+lockdep)" {
		t.Fatalf("timeout = %q, want %q", info.Timeout, "14m0s (exact:kasan+lockdep)")
	}

	// Must NOT reset at +6m (would have fired under standard 5m timeout).
	shard.monitorStep(state, t1.Add(6*time.Minute))
	if resets, _, _ := gce.counts(); resets != 0 {
		t.Fatalf("unexpected early reset under kasan+lockdep flavor: %d", resets)
	}

	// Resets at +14m30s.
	shard.monitorStep(state, t1.Add(14*time.Minute+30*time.Second))
	if resets, _, _ := gce.counts(); resets != 1 {
		t.Fatalf("expected 1 reset at +14m30s, got %d", resets)
	}
}

func TestMonitorPanicSelfRebootAndStuckPanic(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stallGate time.Duration
	}{
		{"DefaultStallGate3m", 3 * time.Minute},
		{"ImmediateStallGate0", 0},
	} {
		t.Run("SelfRebootNoDoubleReset_"+tc.name, func(t *testing.T) {
			objs := map[string][]byte{
				"test-times/ext4.4k": []byte("selftest/005 10.00\n"), // 5m per-test timeout
			}
			_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, func(s *ShardScheduler) {
				s.stallGate = tc.stallGate
				s.stallGateSet = true
			})

			t1 := t0.Add(1 * time.Minute)
			gce.appendSerial(evTestLine("ext4/4k", "", "selftest/005", "100%", "14:01 ext4/4k 100% selftest/005"))
			shard.monitorStep(state, t1)

			// Panic happens 4m30s into the 5m test (preceded by Oops in the same chunk).
			tPanic := t1.Add(4*time.Minute + 30*time.Second)
			gce.appendSerial(
				"[  270.100] BUG: kernel NULL pointer dereference, address: 0000000000000000\n" +
					"[  270.105] Oops: 0002 [#1] SMP NOPTI\n" +
					"[  270.150] Kernel panic - not syncing: Fatal exception\n",
			)
			shard.monitorStep(state, tPanic)
			if resets, _, _ := gce.counts(); resets != 0 {
				t.Fatalf("expected 0 resets when Oops escalates to Panic in same chunk, got %d", resets)
			}

			// At t1+6m (past 5m test timeout, 1m30s after panic), PanicPending grace
			// must still wait for kernel.panic=60 self-reboot without double-resetting.
			shard.monitorStep(state, tPanic.Add(1*time.Minute+30*time.Second))
			if resets, _, _ := gce.counts(); resets != 0 {
				t.Fatalf("expected 0 resets during 5m panic self-reboot grace, got %d", resets)
			}

			// VM self-reboots and emits status/test -> disarms PanicPending cleanly.
			tResume := tPanic.Add(2 * time.Minute)
			gce.appendSerial(
				"[    0.000000] Linux version 6.14.0 (gcc 13.2.0)\n" +
					evStatusLine("", "", "14:08 disk setup") +
					evTestLine("ext4/4k", "", "generic/001", "100%", "14:08 ext4/4k 100% generic/001"),
			)
			shard.monitorStep(state, tResume)

			// Wait another 4m past original panic (still within generic/001's 5m timeout).
			shard.monitorStep(state, tResume.Add(4*time.Minute))
			if resets, _, _ := gce.counts(); resets != 0 {
				t.Fatalf("expected 0 resets after clean self-reboot resume, got %d", resets)
			}

			if got := shard.Info().LastAnomaly; got != "panic on ext4/4k selftest/005" {
				t.Fatalf("LastAnomaly = %q, want %q", got, "panic on ext4/4k selftest/005")
			}

			// Even with clean results.xml and checkReboots=false, sawKernelAnomaly
			// must preserve the .serial file.
			unpacked := filepath.Join(t.TempDir(), "results")
			writeTestResultsXML(t, filepath.Join(unpacked, "ext4", "results-4k", "results.xml"),
				"xfstests-aa", "ext4/4k",
				`  <testcase classname="xfstests.global" name="generic/001" time="2"/>`)
			if err := os.WriteFile(filepath.Join(unpacked, "fstest-completed"), []byte("ext4/4k\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if keep := shard.evaluateUnpackedResults(unpacked, false); !keep {
				t.Fatal("expected sawKernelAnomaly to force keepSerial=true")
			}
		})
	}

	t.Run("StuckPanicResetsAtFiveMinutesAndDuplicateDoesNotExtend", func(t *testing.T) {
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", nil, nil)

		t1 := t0.Add(1 * time.Minute)
		gce.appendSerial(evTestLine("ext4/4k", "", "selftest/005", "100%", "14:01 ext4/4k 100% selftest/005"))
		shard.monitorStep(state, t1)

		tPanic := t1.Add(30 * time.Second)
		gce.appendSerial("[   40.000] Kernel panic - not syncing: hung panic\n")
		shard.monitorStep(state, tPanic)

		// Duplicate panic line 3m later must NOT extend the 5m deadline.
		gce.appendSerial("[  220.000] Kernel panic - not syncing: duplicate line\n")
		shard.monitorStep(state, tPanic.Add(3*time.Minute))
		if resets, _, _ := gce.counts(); resets != 0 {
			t.Fatalf("expected 0 resets at +3m, got %d", resets)
		}

		shard.monitorStep(state, tPanic.Add(4*time.Minute+30*time.Second))
		if resets, _, _ := gce.counts(); resets != 0 {
			t.Fatalf("expected 0 resets at +4m30s, got %d", resets)
		}

		shard.monitorStep(state, tPanic.Add(5*time.Minute))
		if resets, _, _ := gce.counts(); resets != 1 {
			t.Fatalf("expected 1 reset at +5m panic grace expiry, got %d", resets)
		}
	})
}

func TestMonitorStallGateNonPanicAnomalies(t *testing.T) {
	t.Run("Default3mStallGateAndRepeatedSplatsDoNotExtend", func(t *testing.T) {
		objs := map[string][]byte{
			"test-times/ext4.4k": []byte("generic/027 1800.00\n"), // 1h timeout
		}
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, nil)

		t1 := t0.Add(1 * time.Minute)
		gce.appendSerial(evTestLine("ext4/4k", "", "generic/027", "50%", "14:01 ext4/4k 50% generic/027"))
		shard.monitorStep(state, t1)

		tSplat := t1.Add(1 * time.Minute)
		gce.appendSerial("[  180.000] INFO: task xfs_io:1234 blocked for more than 120 seconds.\n")
		shard.monitorStep(state, tSplat)

		// Repeat hung-task splat at +2m must not push the 3m gate forward.
		gce.appendSerial("[  300.000] INFO: task xfs_io:1234 blocked for more than 240 seconds.\n")
		shard.monitorStep(state, tSplat.Add(2*time.Minute))
		if resets, _, _ := gce.counts(); resets != 0 {
			t.Fatalf("expected 0 resets at +2m, got %d", resets)
		}

		shard.monitorStep(state, tSplat.Add(2*time.Minute+30*time.Second))
		if resets, _, _ := gce.counts(); resets != 0 {
			t.Fatalf("expected 0 resets at +2m30s, got %d", resets)
		}

		// At +3m00s, ResetVM fires (56m earlier than the 1h timeout!).
		shard.monitorStep(state, tSplat.Add(3*time.Minute))
		if resets, _, _ := gce.counts(); resets != 1 {
			t.Fatalf("expected 1 reset at +3m stall-gate, got %d", resets)
		}
		if got := shard.Info().LastAnomaly; got != "hung_task on ext4/4k generic/027" {
			t.Fatalf("LastAnomaly = %q, want %q", got, "hung_task on ext4/4k generic/027")
		}
	})

	t.Run("ProgressDisarmsStallGateWhileKeepingSerial", func(t *testing.T) {
		objs := map[string][]byte{
			"test-times/ext4.4k": []byte("generic/027 1800.00\ngeneric/028 1800.00\n"),
		}
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, nil)

		t1 := t0.Add(1 * time.Minute)
		gce.appendSerial(evTestLine("ext4/4k", "", "generic/027", "50%", "14:01 ext4/4k 50% generic/027"))
		shard.monitorStep(state, t1)

		tSplat := t1.Add(1 * time.Minute)
		gce.appendSerial("[  120.000] watchdog: BUG: soft lockup - CPU#0 stuck for 22s! [fsstress:555]\n")
		shard.monitorStep(state, tSplat)

		// Next test starts 1m30s later -> disarms stall-gate!
		tNext := tSplat.Add(1*time.Minute + 30*time.Second)
		gce.appendSerial(evTestLine("ext4/4k", "", "generic/028", "60%", "14:03 ext4/4k 60% generic/028"))
		shard.monitorStep(state, tNext)

		// Even 5m after the original splat, no reset occurs.
		shard.monitorStep(state, tSplat.Add(5*time.Minute))
		if resets, _, _ := gce.counts(); resets != 0 {
			t.Fatalf("expected 0 resets after progress disarmed stall-gate, got %d", resets)
		}

		shard.mu.RLock()
		saw := shard.sawKernelAnomaly
		shard.mu.RUnlock()
		if !saw {
			t.Fatal("expected sawKernelAnomaly to remain true after disarm")
		}
	})

	t.Run("StallGateNeverExtendsNormalPerTestTimeout", func(t *testing.T) {
		objs := map[string][]byte{
			"test-times/ext4.4k": []byte("generic/001 5.00\n"), // 5m per-test timeout
		}
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, func(s *ShardScheduler) {
			s.stallGate = 10 * time.Minute
			s.stallGateSet = true
		})

		t1 := t0.Add(1 * time.Minute)
		gce.appendSerial(evTestLine("ext4/4k", "", "generic/001", "10%", "14:01 ext4/4k 10% generic/001"))
		shard.monitorStep(state, t1)

		// RCU stall at t1+2m arms 10m stall-gate (would expire at t1+12m).
		gce.appendSerial("[  120.000] INFO: rcu_preempt self-detected stall on CPU\n")
		shard.monitorStep(state, t1.Add(2*time.Minute))
		if resets, _, _ := gce.counts(); resets != 0 {
			t.Fatalf("unexpected early reset: %d", resets)
		}

		// Normal 5m per-test timeout still fires at t1+5m30s!
		shard.monitorStep(state, t1.Add(5*time.Minute+30*time.Second))
		if resets, _, _ := gce.counts(); resets != 1 {
			t.Fatalf("expected 5m per-test timeout to fire even with 10m stall-gate, got %d resets", resets)
		}
	})

	t.Run("StallGateZeroImmediateResetEvenWithTrailingTestInSameChunk", func(t *testing.T) {
		objs := map[string][]byte{
			"test-times/ext4.4k": []byte("generic/001 1800.00\ngeneric/002 1800.00\n"),
		}
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, func(s *ShardScheduler) {
			s.stallGate = 0
			s.stallGateSet = true
		})

		gce.appendSerial(
			evTestLine("ext4/4k", "", "generic/001", "10%", "14:01 ext4/4k 10% generic/001") +
				"[   40.000] BUG: kernel NULL pointer dereference, address: 0000000000000000\n" +
				evTestLine("ext4/4k", "", "generic/002", "20%", "14:01 ext4/4k 20% generic/002"),
		)
		shard.monitorStep(state, t0.Add(1*time.Minute))
		if resets, _, _ := gce.counts(); resets != 1 {
			t.Fatalf("expected immediate reset on Oops with --stall-gate 0 even with trailing test, got %d", resets)
		}
	})

	t.Run("IgnoredWarningsAndLockdepNeverResetOrMarkAnomaly", func(t *testing.T) {
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", nil, func(s *ShardScheduler) {
			s.stallGate = 0
			s.stallGateSet = true
		})

		gce.appendSerial(
			evTestLine("ext4/4k", "", "generic/001", "10%", "14:01 ext4/4k 10% generic/001") +
				"[   10.000] WARNING: CPU: 0 PID: 123 at fs/ext4/inode.c:42\n" +
				"[   11.000] BUG: MAX_LOCKDEP_CHAIN_HLOCKS too low!\n" +
				"[   12.000] BUG: sleeping function called from invalid context at mm/slab.c:99\n" +
				"[   13.000] Out of memory: Killed process 999 (fsstress)\n",
		)
		shard.monitorStep(state, t0.Add(1*time.Minute))
		if resets, _, _ := gce.counts(); resets != 0 {
			t.Fatalf("expected 0 resets for ignored kernel warnings, got %d", resets)
		}
		if info := shard.Info(); info.LastAnomaly != "" {
			t.Fatalf("expected empty LastAnomaly, got %q", info.LastAnomaly)
		}
		shard.mu.RLock()
		saw := shard.sawKernelAnomaly
		shard.mu.RUnlock()
		if saw {
			t.Fatal("expected sawKernelAnomaly == false for ignored warnings")
		}
	})
}

func TestMonitorPerTestTimeoutsAndModifiers(t *testing.T) {
	objs := map[string][]byte{
		"test-times/ext4.4k": []byte("generic/001 3.25\ngeneric/224 120.50\ngeneric/027 1800.00\n"),
	}

	t.Run("FastMediumLongUnknownAndCleanupPhase", func(t *testing.T) {
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, nil)

		cases := []struct {
			evLine      string
			wantTimeout string
		}{
			{evTestLine("ext4/4k", "", "generic/001", "10%", "14:01 ext4/4k 10% generic/001"), "5m0s (exact)"},
			{evTestLine("ext4/4k", "", "generic/224", "20%", "14:02 ext4/4k 20% generic/224"), "10m2s (exact)"},
			{evTestLine("ext4/4k", "", "generic/027", "30%", "14:03 ext4/4k 30% generic/027"), "1h0m0s (exact)"},
			{evTestLine("ext4/4k", "", "selftest/006", "40%", "14:04 ext4/4k 40% selftest/006"), "1h0m0s (default)"},
			// Non-test post-test cleanup phase must restore full ceiling timeout so slow fsck/xz never gets killed.
			{evStatusLine("ext4/4k", "", "14:05 ext4/4k post-test cleanup"), "1h0m0s (phase)"},
		}
		now := t0
		for _, tc := range cases {
			now = now.Add(30 * time.Second)
			gce.appendSerial(tc.evLine)
			shard.monitorStep(state, now)
			if got := shard.Info().Timeout; got != tc.wantTimeout {
				t.Fatalf("after %q: Timeout = %q, want %q", strings.TrimSpace(tc.evLine), got, tc.wantTimeout)
			}
		}

		// Stay in post-test cleanup for 20m (well past 5m): must NOT reset!
		shard.monitorStep(state, now.Add(20*time.Minute))
		if resets, _, _ := gce.counts(); resets != 0 {
			t.Fatalf("post-test cleanup was reset early: %d", resets)
		}
	})

	t.Run("SoakStressAndNoPerTestTimeout", func(t *testing.T) {
		_, shardSoak, gceSoak, stSoak, t0 := newTestMonitorHarness(t, "ext4/4k", objs, func(s *ShardScheduler) {
			s.soakDuration = 3 * time.Minute // smoke -> 8m floor
		})
		gceSoak.appendSerial(evTestLine("ext4/4k", "", "generic/001", "10%", "14:01 ext4/4k 10% generic/001"))
		shardSoak.monitorStep(stSoak, t0.Add(time.Minute))
		if got := shardSoak.Info().Timeout; got != "8m0s (exact)" {
			t.Fatalf("soak timeout = %q, want 8m0s (exact)", got)
		}

		_, shardStress, gceStress, stStress, t0 := newTestMonitorHarness(t, "ext4/4k", objs, func(s *ShardScheduler) {
			s.hasStress = true
		})
		gceStress.appendSerial(evTestLine("ext4/4k", "", "generic/224", "10%", "14:01 ext4/4k 10% generic/224"))
		shardStress.monitorStep(stStress, t0.Add(time.Minute))
		if got := shardStress.Info().Timeout; got != "18m4s (exact)" {
			t.Fatalf("stress timeout = %q, want 18m4s (exact)", got)
		}

		_, shardFixed, gceFixed, stFixed, t0 := newTestMonitorHarness(t, "ext4/4k", objs, func(s *ShardScheduler) {
			s.noPerTestTimeout = true
		})
		gceFixed.appendSerial(evTestLine("ext4/4k", "", "generic/001", "10%", "14:01 ext4/4k 10% generic/001"))
		shardFixed.monitorStep(stFixed, t0.Add(time.Minute))
		if got := shardFixed.Info().Timeout; got != "1h0m0s (fixed)" {
			t.Fatalf("fixed timeout = %q, want 1h0m0s (fixed)", got)
		}
	})
}

func TestMonitorCircuitBreakers(t *testing.T) {
	t.Run("ThreeEarlyBootPanicsWithoutTestAbortsCrash", func(t *testing.T) {
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", nil, nil)

		// Boot 1 panic -> panicsWithoutTest=1
		gce.appendSerial("[ 0.000] Linux version 6.14.0\n[ 2.000] Kernel panic - not syncing: VFS: Unable to mount root fs\n")
		if done := shard.monitorStep(state, t0.Add(30*time.Second)); done {
			t.Fatal("should not abort on 1st panic")
		}
		// Boot 2 panic -> panicsWithoutTest=2
		gce.appendSerial("[ 0.000] Linux version 6.14.0\n[ 2.000] Kernel panic - not syncing: VFS: Unable to mount root fs\n")
		if done := shard.monitorStep(state, t0.Add(90*time.Second)); done {
			t.Fatal("should not abort on 2nd panic")
		}
		// Boot 3 panic -> panicsWithoutTest=3 -> circuit breaker aborts with Crash!
		gce.appendSerial("[ 0.000] Linux version 6.14.0\n[ 2.000] Kernel panic - not syncing: VFS: Unable to mount root fs\n")
		if done := shard.monitorStep(state, t0.Add(150*time.Second)); !done {
			t.Fatal("expected 3rd consecutive boot panic to abort monitor")
		}
		if shard.getResult() != server.Crash {
			t.Fatalf("result = %v, want server.Crash", shard.getResult())
		}
		if _, _, deletes := gce.counts(); deletes != 1 {
			t.Fatalf("expected 1 DeleteInstance call, got %d", deletes)
		}
	})

	t.Run("RepeatTwoSelftest005DoesNotTripCircuitBreaker", func(t *testing.T) {
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", nil, nil)

		// Repeat 1 (50%): test starts -> panics -> self-reboots.
		gce.appendSerial(evTestLine("ext4/4k", "", "selftest/005", "50%", "14:01 ext4/4k 50% selftest/005"))
		gce.appendSerial("[ 40.000] Kernel panic - not syncing: sysrq\n")
		if done := shard.monitorStep(state, t0.Add(1*time.Minute)); done {
			t.Fatal("unexpected abort on repeat 1")
		}
		// Repeat 2 (100%): self-reboots -> test starts (resets counters!) -> panics.
		gce.appendSerial("[ 0.000] Linux version 6.14.0\n" +
			evStatusLine("", "", "14:03 disk setup") +
			evTestLine("ext4/4k", "", "selftest/005", "100%", "14:03 ext4/4k 100% selftest/005") +
			"[ 40.000] Kernel panic - not syncing: sysrq\n")
		if done := shard.monitorStep(state, t0.Add(3*time.Minute)); done {
			t.Fatal("unexpected abort on repeat 2")
		}
		// Self-reboots, completes, VM exits cleanly.
		gce.appendSerial("[ 0.000] Linux version 6.14.0\n" + evStatusLine("ext4/4k", "", "14:05 ext4/4k tests complete"))
		if done := shard.monitorStep(state, t0.Add(5*time.Minute)); done {
			t.Fatal("unexpected abort on completion")
		}
		gce.setNotFound(true)
		if done := shard.monitorStep(state, t0.Add(6*time.Minute)); !done {
			t.Fatal("expected clean exit on NotFound")
		}
		if shard.getResult() != server.DefaultResult {
			t.Fatalf("result = %v, want DefaultResult", shard.getResult())
		}
	})

	t.Run("ThreeResetsWithoutTestAbortsHang", func(t *testing.T) {
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", nil, func(s *ShardScheduler) {
			s.monitorTimeout = 5 * time.Minute
		})

		now := t0
		for i := 1; i <= 3; i++ {
			now = now.Add(1 * time.Minute)
			gce.appendSerial(evStatusLine("", "", fmt.Sprintf("14:%02d disk setup", i)))
			if done := shard.monitorStep(state, now); done {
				t.Fatalf("unexpected exit on boot %d setup", i)
			}
			now = now.Add(5*time.Minute + 30*time.Second)
			done := shard.monitorStep(state, now)
			if i < 3 && done {
				t.Fatalf("unexpected abort on reset %d", i)
			}
			if i == 3 && !done {
				t.Fatal("expected 3rd reset without test progress to abort monitor")
			}
		}
		if shard.getResult() != server.Hang {
			t.Fatalf("result = %v, want server.Hang", shard.getResult())
		}
		if resets, _, deletes := gce.counts(); resets != 2 || deletes != 1 {
			t.Fatalf("expected 2 resets + 1 delete, got resets=%d deletes=%d", resets, deletes)
		}
	})

	t.Run("FiveStuckResetsOnSameTestAbortsHang", func(t *testing.T) {
		objs := map[string][]byte{
			"test-times/ext4.4k": []byte("generic/475 5.00\n"), // 5m timeout
		}
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, nil)

		now := t0
		for i := 1; i <= 5; i++ {
			now = now.Add(1 * time.Minute)
			gce.appendSerial(
				evStatusLine("", "", "14:01 disk setup") +
					evTestLine("ext4/4k", "", "generic/475", "50%", "14:01 ext4/4k 50% generic/475"),
			)
			if done := shard.monitorStep(state, now); done {
				t.Fatalf("unexpected exit on attempt %d start", i)
			}
			now = now.Add(5*time.Minute + 30*time.Second)
			done := shard.monitorStep(state, now)
			if i < 5 && done {
				t.Fatalf("unexpected abort on attempt %d", i)
			}
			if i == 5 && !done {
				t.Fatal("expected 5th stuck reset on same test to abort monitor")
			}
		}
		if shard.getResult() != server.Hang {
			t.Fatalf("result = %v, want server.Hang", shard.getResult())
		}
		if resets, _, deletes := gce.counts(); resets != 4 || deletes != 1 {
			t.Fatalf("expected 4 resets + 1 delete, got resets=%d deletes=%d", resets, deletes)
		}
	})

	t.Run("RepeatedStuckTestWithInterveningTestsAbortsHang", func(t *testing.T) {
		objs := map[string][]byte{
			"test-times/xfs.logdev": []byte("generic/001 5.00\nxfs/137 5.00\n"), // 5m timeout
		}
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "xfs/logdev", objs, nil)

		now := t0
		for i := 1; i <= 5; i++ {
			now = now.Add(1 * time.Minute)
			gce.appendSerial(
				"[ 0.000] Linux version 7.4.0\n" +
					evStatusLine("", "", "14:01 disk setup") +
					evTestLine("xfs/logdev", "", "generic/001", "67%", "14:01 xfs/logdev 67% generic/001") +
					evTestLine("xfs/logdev", "", "xfs/137", "67%", "14:02 xfs/logdev 67% xfs/137"),
			)
			if done := shard.monitorStep(state, now); done {
				t.Fatalf("unexpected exit on pass %d start", i)
			}
			now = now.Add(5*time.Minute + 30*time.Second)
			done := shard.monitorStep(state, now)
			if i < 5 && done {
				t.Fatalf("unexpected abort on pass %d", i)
			}
			if i == 5 && !done {
				t.Fatal("expected 5th stuck timeout on xfs/137 across intervening tests to abort monitor")
			}
		}
		if shard.getResult() != server.Hang {
			t.Fatalf("result = %v, want server.Hang", shard.getResult())
		}
		if got := shard.getStatus(); got != "stuck loop on xfs/logdev xfs/137" {
			t.Fatalf("status = %q, want %q", got, "stuck loop on xfs/logdev xfs/137")
		}
		if resets, _, deletes := gce.counts(); resets != 4 || deletes != 1 {
			t.Fatalf("expected 4 resets + 1 delete, got resets=%d deletes=%d", resets, deletes)
		}
	})

	t.Run("RepeatedPanicWithInterveningTestsAbortsHang", func(t *testing.T) {
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "xfs/logdev", nil, nil)

		now := t0
		for i := 1; i <= 5; i++ {
			now = now.Add(2 * time.Minute)
			gce.appendSerial(
				"[ 0.000] Linux version 7.4.0\n" +
					evStatusLine("", "", "14:01 disk setup") +
					evTestLine("xfs/logdev", "", "generic/001", "67%", "14:01 xfs/logdev 67% generic/001") +
					evTestLine("xfs/logdev", "", "xfs/137", "67%", "14:02 xfs/logdev 67% xfs/137") +
					"[ 40.000] Kernel panic - not syncing: fatal\n",
			)
			done := shard.monitorStep(state, now)
			if i < 5 && done {
				t.Fatalf("unexpected abort on panic pass %d", i)
			}
			if i == 5 && !done {
				t.Fatal("expected 5th panic on xfs/137 across intervening tests to abort monitor")
			}
		}
		if shard.getResult() != server.Hang {
			t.Fatalf("result = %v, want server.Hang", shard.getResult())
		}
		if got := shard.getStatus(); got != "stuck panic loop on xfs/logdev xfs/137" {
			t.Fatalf("status = %q, want %q", got, "stuck panic loop on xfs/logdev xfs/137")
		}
		if _, _, deletes := gce.counts(); deletes != 1 {
			t.Fatalf("expected 1 delete, got %d", deletes)
		}
	})

	t.Run("PostResetResumeLoopReplayingCompletedTestsAbortsFast", func(t *testing.T) {
		objs := map[string][]byte{
			"test-times/xfs.logdev": []byte("xfs/137 5.00\n"), // 5m timeout
		}
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "xfs/logdev", objs, nil)

		// Pass 1: run generic/001..003 and hang on xfs/137 at 67%.
		t1 := t0.Add(1 * time.Minute)
		gce.appendSerial(
			evStatusLine("xfs/logdev", "", "14:01 xfs/logdev setup config") +
				evTestLine("xfs/logdev", "", "generic/001", "1%", "14:01 xfs/logdev 1% generic/001") +
				evTestLine("xfs/logdev", "", "generic/002", "2%", "14:01 xfs/logdev 2% generic/002") +
				evTestLine("xfs/logdev", "", "generic/003", "3%", "14:01 xfs/logdev 3% generic/003") +
				evTestLine("xfs/logdev", "", "xfs/137", "67%", "14:02 xfs/logdev 67% xfs/137"),
		)
		if done := shard.monitorStep(state, t1); done {
			t.Fatal("unexpected exit on pass 1 start")
		}

		// xfs/137 times out -> LTM resets VM (1st reset).
		t2 := t1.Add(5*time.Minute + 30*time.Second)
		if done := shard.monitorStep(state, t2); done {
			t.Fatal("unexpected abort on first xfs/137 timeout")
		}
		if resets, _, deletes := gce.counts(); resets != 1 || deletes != 0 {
			t.Fatalf("expected 1 reset and 0 deletes, got resets=%d deletes=%d", resets, deletes)
		}

		// Pass 2: broken runtests.sh fails to skip completed tests and restarts
		// generic/001..003 at 67%. LTM must abort immediately on the 3rd replayed test.
		t3 := t2.Add(2 * time.Minute)
		gce.appendSerial(
			"[ 0.000] Linux version 7.4.0\n" +
				evStatusLine("", "", "14:09 disk setup") +
				evStatusLine("xfs/logdev", "", "14:09 xfs/logdev setup config") +
				evTestLine("xfs/logdev", "", "generic/001", "67%", "14:09 xfs/logdev 67% generic/001") +
				evTestLine("xfs/logdev", "", "generic/002", "67%", "14:09 xfs/logdev 67% generic/002") +
				evTestLine("xfs/logdev", "", "generic/003", "67%", "14:09 xfs/logdev 67% generic/003"),
		)
		if done := shard.monitorStep(state, t3); !done {
			t.Fatal("expected post-reset resume loop to abort monitor on 3rd replayed test")
		}
		if shard.getResult() != server.Hang {
			t.Fatalf("result = %v, want server.Hang", shard.getResult())
		}
		if got := shard.getStatus(); got != "resume loop on xfs/logdev" {
			t.Fatalf("status = %q, want %q", got, "resume loop on xfs/logdev")
		}
		if resets, _, deletes := gce.counts(); resets != 1 || deletes != 1 {
			t.Fatalf("expected 1 reset + 1 delete, got resets=%d deletes=%d", resets, deletes)
		}
		shard.mu.RLock()
		evs := append([]shardEventRecord(nil), shard.eventHistory...)
		shard.mu.RUnlock()
		foundDetail := false
		for _, e := range evs {
			if strings.Contains(e.Summary, "VM re-ran 3 already-completed tests in xfs/logdev at 67%") {
				foundDetail = true
			}
		}
		if !foundDetail {
			t.Fatalf("expected detailed resume-loop record in eventHistory, got %+v", evs)
		}
	})

	t.Run("PostPanicResumeLoopReplayingCompletedTestsAbortsFast", func(t *testing.T) {
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "xfs/logdev", nil, nil)

		t1 := t0.Add(1 * time.Minute)
		gce.appendSerial(
			evStatusLine("xfs/logdev", "", "14:01 xfs/logdev setup config") +
				evTestLine("xfs/logdev", "", "generic/001", "1%", "14:01 xfs/logdev 1% generic/001") +
				evTestLine("xfs/logdev", "", "generic/002", "2%", "14:01 xfs/logdev 2% generic/002") +
				evTestLine("xfs/logdev", "", "generic/003", "3%", "14:01 xfs/logdev 3% generic/003") +
				evTestLine("xfs/logdev", "", "xfs/137", "67%", "14:02 xfs/logdev 67% xfs/137") +
				"[ 40.000] Kernel panic - not syncing: fatal\n",
		)
		if done := shard.monitorStep(state, t1); done {
			t.Fatal("unexpected abort on first panic")
		}

		// Kernel self-reboots and broken runtests.sh replays generic/001..003 at 67%.
		t2 := t1.Add(2 * time.Minute)
		gce.appendSerial(
			"[ 0.000] Linux version 7.4.0\n" +
				evStatusLine("xfs/logdev", "", "14:04 xfs/logdev setup config") +
				evTestLine("xfs/logdev", "", "generic/001", "67%", "14:04 xfs/logdev 67% generic/001") +
				evTestLine("xfs/logdev", "", "generic/002", "67%", "14:04 xfs/logdev 67% generic/002") +
				evTestLine("xfs/logdev", "", "generic/003", "67%", "14:04 xfs/logdev 67% generic/003"),
		)
		if done := shard.monitorStep(state, t2); !done {
			t.Fatal("expected post-panic resume loop to abort monitor on 3rd replayed test")
		}
		if shard.getResult() != server.Hang {
			t.Fatalf("result = %v, want server.Hang", shard.getResult())
		}
		if got := shard.getStatus(); got != "resume loop on xfs/logdev" {
			t.Fatalf("status = %q, want %q", got, "resume loop on xfs/logdev")
		}
	})

	t.Run("HealthyResumeRepeatCleanupAndFailLoopDoNotTripResumeBreaker", func(t *testing.T) {
		objs := map[string][]byte{
			"test-times/ext4.4k": []byte("generic/004 5.00\n"), // 5m timeout
		}
		_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, nil)

		// Repeat 1 runs generic/001..004, times out on generic/004 (last test of repeat 1 at 50%).
		t1 := t0.Add(1 * time.Minute)
		gce.appendSerial(
			evStatusLine("ext4/4k", "", "14:01 ext4/4k setup config") +
				evTestLine("ext4/4k", "", "generic/001", "12%", "14:01 ext4/4k 12% generic/001") +
				evTestLine("ext4/4k", "", "generic/002", "25%", "14:01 ext4/4k 25% generic/002") +
				evTestLine("ext4/4k", "", "generic/003", "37%", "14:01 ext4/4k 37% generic/003") +
				evTestLine("ext4/4k", "", "generic/004", "50%", "14:01 ext4/4k 50% generic/004"),
		)
		if done := shard.monitorStep(state, t1); done {
			t.Fatal("unexpected exit on repeat 1")
		}
		t2 := t1.Add(5*time.Minute + 30*time.Second)
		if done := shard.monitorStep(state, t2); done {
			t.Fatal("unexpected abort on generic/004 timeout")
		}

		// After reset, repeat 1 finishes with post-test cleanup, then repeat 2 legitimately
		// re-runs generic/001..003 (even while progress stays at 50% on a large suite)
		// plus a -L 4 fail-loop on generic/003.
		t3 := t2.Add(2 * time.Minute)
		gce.appendSerial(
			"[ 0.000] Linux version 7.4.0\n" +
				evStatusLine("ext4/4k", "", "14:09 ext4/4k setup config") +
				evStatusLine("ext4/4k", "", "14:09 ext4/4k post-test cleanup") +
				evTestLine("ext4/4k", "", "generic/001", "50%", "14:09 ext4/4k 50% generic/001") +
				evTestLine("ext4/4k", "", "generic/002", "50%", "14:09 ext4/4k 50% generic/002") +
				evTestLine("ext4/4k", "", "generic/003", "50%", "14:09 ext4/4k 50% generic/003") +
				evTestLine("ext4/4k", "", "generic/003", "50%", "14:09 ext4/4k 50% generic/003") +
				evTestLine("ext4/4k", "", "generic/003", "50%", "14:09 ext4/4k 50% generic/003") +
				evTestLine("ext4/4k", "", "generic/003", "50%", "14:09 ext4/4k 50% generic/003"),
		)
		if done := shard.monitorStep(state, t3); done {
			t.Fatal("post-test cleanup repeat boundary must not trip resume-loop breaker")
		}

		// Now simulate another crash on generic/003 followed by a -L 4 retry on the single
		// unsynced test generic/003 and then forward progress to unseen generic/005.
		t4 := t3.Add(6 * time.Minute)
		gce.appendSerial("[ 50.000] Kernel panic - not syncing: transient\n")
		if done := shard.monitorStep(state, t4); done {
			t.Fatal("unexpected abort on transient panic")
		}
		t5 := t4.Add(2 * time.Minute)
		gce.appendSerial(
			"[ 0.000] Linux version 7.4.0\n" +
				evStatusLine("ext4/4k", "", "14:17 ext4/4k setup config") +
				evTestLine("ext4/4k", "", "generic/003", "50%", "14:17 ext4/4k 50% generic/003") +
				evTestLine("ext4/4k", "", "generic/003", "50%", "14:17 ext4/4k 50% generic/003") +
				evTestLine("ext4/4k", "", "generic/003", "50%", "14:17 ext4/4k 50% generic/003") +
				evTestLine("ext4/4k", "", "generic/003", "50%", "14:17 ext4/4k 50% generic/003") +
				evTestLine("ext4/4k", "", "generic/005", "62%", "14:17 ext4/4k 62% generic/005"),
		)
		if done := shard.monitorStep(state, t5); done {
			t.Fatal("single-test fail-loop followed by unseen test must not trip resume-loop breaker")
		}
		if state.postIncidentResumeActive {
			t.Fatal("expected unseen test generic/005 to disarm postIncidentResumeActive")
		}

		// Spot preemption (TERMINATED) must disarm any pending post-incident resume watch.
		t6 := t5.Add(1 * time.Minute)
		gce.appendSerial("[ 60.000] Kernel panic - not syncing: pre-preempt\n")
		if done := shard.monitorStep(state, t6); done {
			t.Fatal("unexpected abort on pre-preempt panic")
		}
		if !state.postIncidentResumeActive {
			t.Fatal("expected panic to arm postIncidentResumeActive")
		}
		gce.setInstanceStatus("TERMINATED")
		if done := shard.monitorStep(state, t6.Add(30*time.Second)); done {
			t.Fatal("unexpected exit on TERMINATED")
		}
		if state.postIncidentResumeActive {
			t.Fatal("expected Spot TERMINATED to disarm postIncidentResumeActive")
		}
	})
}

func TestMonitorSpotTerminatedAndSerialGapDrain(t *testing.T) {
	objs := map[string][]byte{
		"test-times/ext4.4k": []byte("generic/001 5.00\n"), // 5m timeout
	}
	_, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, nil)

	// Start generic/001, arm an anomaly, and leave a partial line in the scanner.
	t1 := t0.Add(1 * time.Minute)
	gce.appendSerial(
		evTestLine("ext4/4k", "", "generic/001", "10%", "14:01 ext4/4k 10% generic/001") +
			"[  120.000] INFO: task xfs_io:42 blocked for more than 120 seconds.\n" +
			"GCE-XFSTESTS-EVENT: v1 kind=test ts=1764424800 cfg=ext4/4k", // unterminated partial line
	)
	shard.monitorStep(state, t1)
	if state.activeAnomaly == nil {
		t.Fatal("expected activeAnomaly armed before preemption")
	}

	// Spot VM gets preempted -> TERMINATED.
	gce.setInstanceStatus("TERMINATED")
	tTerm := t1.Add(30 * time.Second)
	if done := shard.monitorStep(state, tTerm); done {
		t.Fatal("unexpected exit on TERMINATED")
	}
	if state.offset != 0 || state.activeAnomaly != nil {
		t.Fatalf("expected offset=0 and activeAnomaly=nil on TERMINATED, got offset=%d anomaly=%+v", state.offset, state.activeAnomaly)
	}

	// Wait 2m while TERMINATED -> StartVM called, must NOT fall through to ResetVM!
	if done := shard.monitorStep(state, tTerm.Add(2*time.Minute)); done {
		t.Fatal("unexpected exit while waiting to restart TERMINATED VM")
	}
	if resets, starts, _ := gce.counts(); resets != 0 || starts != 1 {
		t.Fatalf("expected 0 resets and 1 start while TERMINATED, got resets=%d starts=%d", resets, starts)
	}

	// Spot VM comes back RUNNING 10m later (past generic/001's 5m timeout!):
	// vmtestStart must refresh on TERMINATED->RUNNING so no spurious timeout fires.
	gce.resetSerialBuffer()
	gce.setInstanceStatus("RUNNING")
	gce.appendSerial(" flavor=- test=bogus progress=99% | bogus\n") // would corrupt if ResetPartial failed!
	tBack := tTerm.Add(10 * time.Minute)
	if done := shard.monitorStep(state, tBack); done {
		t.Fatal("unexpected exit when Spot VM resumed RUNNING")
	}
	if resets, _, _ := gce.counts(); resets != 0 {
		t.Fatalf("expected 0 resets when Spot VM came back RUNNING, got %d", resets)
	}

	// Simulate a serial buffer gap (output.Start > offset) and multi-chunk drain (>512 KiB).
	gce.maxChunkBytes = serialDrainChunkThreshold
	bigPad := strings.Repeat("x", serialDrainChunkThreshold+1024) + "\n"
	gce.appendSerial(bigPad + evTestLine("ext4/4k", "", "generic/002", "20%", "14:15 ext4/4k 20% generic/002"))
	gce.dropSerialPrefix(100) // force output.Start > state.offset
	shard.monitorStep(state, tBack.Add(30*time.Second))

	if got := shard.getStatus(); got != "14:15 ext4/4k 20% generic/002" {
		t.Fatalf("expected multi-chunk drain to parse generic/002, got status %q", got)
	}
	serialBytes, err := os.ReadFile(shard.serialOutputPath)
	if err != nil {
		t.Fatalf("failed to read serial log: %v", err)
	}
	if !strings.Contains(string(serialBytes), "!=====Missing data from ") {
		t.Fatalf("expected missing data marker in serial log")
	}
}

func TestMonitorConcurrentInfoAndCreateInfoEvents(t *testing.T) {
	objs := map[string][]byte{
		"test-times/ext4.4k": []byte("generic/001 5.00\n"),
	}
	sharder, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, nil)

	var wg sync.WaitGroup
	stopReaders := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					_ = shard.Info()
					_ = sharder.Info()
				}
			}
		}()
	}

	now := t0
	for i := 1; i <= 5; i++ {
		now = now.Add(30 * time.Second)
		gce.appendSerial(evTestLine("ext4/4k", "kasan", fmt.Sprintf("generic/%03d", i), fmt.Sprintf("%d%%", i*10),
			fmt.Sprintf("14:%02d ext4/4k %d%% generic/%03d", i, i*10, i)))
		shard.monitorStep(state, now)
	}
	now = now.Add(30 * time.Second)
	gce.appendSerial("[  180.000] INFO: task xfs_io:77 blocked for more than 120 seconds.\n")
	shard.monitorStep(state, now)
	shard.monitorStep(state, now.Add(3*time.Minute))

	close(stopReaders)
	wg.Wait()

	// Verify createInfo writes monitor events into aggDir/ltm-info.
	if err := os.MkdirAll(sharder.aggDir, 0755); err != nil {
		t.Fatal(err)
	}
	sharder.createInfo()
	ltmInfoBytes, err := os.ReadFile(filepath.Join(sharder.aggDir, "ltm-info"))
	if err != nil {
		t.Fatalf("failed to read ltm-info: %v", err)
	}
	ltmInfo := string(ltmInfoBytes)
	for _, want := range []string{
		"monitor events:",
		"Detected hung_task on ext4/4k generic/005",
		"ResetVM: stalled for 3m0s after hung_task on ext4/4k generic/005",
	} {
		if !strings.Contains(ltmInfo, want) {
			t.Errorf("ltm-info missing %q:\n%s", want, ltmInfo)
		}
	}
}

func TestMonitorWarnEventPreservesStateAndSerialLog(t *testing.T) {
	objs := map[string][]byte{
		"test-times/ext4.4k": []byte("generic/001 10.00\n"),
	}
	sharder, shard, gce, state, t0 := newTestMonitorHarness(t, "ext4/4k", objs, nil)

	// Start generic/001 and arm a hung_task anomaly.
	t1 := t0.Add(30 * time.Second)
	gce.appendSerial(evTestLine("ext4/4k", "", "generic/001", "10%", "14:01 ext4/4k 10% generic/001"))
	shard.monitorStep(state, t1)

	shard.mu.RLock()
	origStatus := shard.vmStatus
	origTest := shard.currentTest
	origStart := shard.vmtestStart
	origTimeout := shard.currentTimeout
	shard.mu.RUnlock()

	t2 := t1.Add(30 * time.Second)
	gce.appendSerial("[  120.000] INFO: task xfs_io:77 blocked for more than 120 seconds.\n")
	shard.monitorStep(state, t2)
	if state.activeAnomaly == nil {
		t.Fatal("expected hung_task anomaly to be armed")
	}

	// Emit a kind=warn event: must NOT clear currentTest, vmStatus, vmtestStart,
	// currentTimeout, or activeAnomaly.
	t3 := t2.Add(30 * time.Second)
	gce.appendSerial("GCE-XFSTESTS-EVENT: v1 kind=warn ts=1764424890 cfg=ext4/4k flavor=- test=generic/001 reason=test_dir_enospc | 14:02 ext4/4k TEST_DIR enospc (avail=0KiB used=8192000KiB total=8192000KiB before generic/001)\n")
	shard.monitorStep(state, t3)

	shard.mu.RLock()
	gotStatus := shard.vmStatus
	gotTest := shard.currentTest
	gotStart := shard.vmtestStart
	gotTimeout := shard.currentTimeout
	sawWarn := shard.sawTestDirWarning
	warns := append([]string(nil), shard.testDirWarnings...)
	shard.mu.RUnlock()

	if gotStatus != origStatus || gotTest != origTest || !gotStart.Equal(origStart) || gotTimeout != origTimeout {
		t.Fatalf("kind=warn mutated shard state: status=%q/%q test=%q/%q start=%v/%v timeout=%v/%v",
			gotStatus, origStatus, gotTest, origTest, gotStart, origStart, gotTimeout, origTimeout)
	}
	if state.activeAnomaly == nil {
		t.Fatal("kind=warn unexpectedly disarmed activeAnomaly")
	}
	if !sawWarn || len(warns) != 1 || !strings.Contains(warns[0], "TEST_DIR enospc") {
		t.Fatalf("expected recorded TEST_DIR warning, got sawWarn=%v warns=%v", sawWarn, warns)
	}

	// createInfo must list the TEST_DIR warning in monitor events.
	if err := os.MkdirAll(sharder.aggDir, 0755); err != nil {
		t.Fatal(err)
	}
	sharder.createInfo()
	ltmInfo, err := os.ReadFile(filepath.Join(sharder.aggDir, "ltm-info"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ltmInfo), "TEST_DIR warning: 14:02 ext4/4k TEST_DIR enospc") {
		t.Fatalf("ltm-info missing TEST_DIR warning:\n%s", string(ltmInfo))
	}

	// Even when unpacked results are otherwise completely clean, keepSerial must be true.
	cleanDir := t.TempDir()
	writeTestResultsXML(t, filepath.Join(cleanDir, "ext4", "results-4k", "results.xml"),
		shard.name, "ext4/4k",
		`  <testcase classname="xfstests.global" name="generic/001" time="5"/>`)
	if err := os.WriteFile(filepath.Join(cleanDir, "fstest-completed"), []byte("ext4/4k\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if !shard.evaluateUnpackedResults(cleanDir, false) {
		t.Fatal("expected keepSerial=true when sawTestDirWarning is set")
	}
}

func TestIsObjectNotExistHelper(t *testing.T) {
	if !gcp.IsObjectNotExist(gcp.ErrObjectNotExist) {
		t.Fatal("expected IsObjectNotExist(ErrObjectNotExist) == true")
	}
}

func TestMonitorStepMarksQuotaMaterialized(t *testing.T) {
	now := time.Date(2026, 12, 5, 18, 30, 0, 0, time.UTC)
	ledger := newQuotaLedger()
	ledger.nowFn = func() time.Time { return now }
	ledger.grace = 30 * time.Second

	regions := []*gcp.RegionQuota{
		makeRegionQuota("us-west8", []string{"us-west8-c"}, map[string]int{
			"E2_CPUS": 24, "IN_USE_ADDRESSES": 8, "SSD_TOTAL_GB": 500,
		}),
	}
	ids := ledger.Reserve([]ShardPlan{
		{Configs: []string{"ext4/4k"}, Zone: "us-west8-c", Region: "us-west8", Req: e2Std2Req()},
	}, regions)

	_, shard, gce, state, _ := newTestMonitorHarness(t, "ext4/4k", nil, nil)
	shard.quotaLedger = ledger
	shard.reservationID = ids[0]

	// Boot disk only: monitorStep marks VM materialized, NOT scratch disk.
	gce.setDisks([]*compute.AttachedDisk{
		{Boot: true, Type: "PERSISTENT", DeviceName: shard.name},
	})
	shard.monitorStep(state, now)

	now = now.Add(35 * time.Second)
	adjR, _, _ := ledger.ApplyAndCount(regions, nil)
	if got := adjR[0].Metrics["E2_CPUS"].Remaining; got != 24 {
		t.Fatalf("after VM materialized + grace E2_CPUS = %d, want 24", got)
	}
	if got := adjR[0].Metrics["SSD_TOTAL_GB"].Remaining; got != 400 {
		t.Fatalf("before scratch disk attached SSD_TOTAL_GB = %d, want 400", got)
	}

	// Once gce-setup-scratch attaches the persistent scratch disk, monitorStep
	// marks the deferred disk materialized and it expires after grace.
	gce.setDisks([]*compute.AttachedDisk{
		{Boot: true, Type: "PERSISTENT", DeviceName: shard.name},
		{Boot: false, Type: "PERSISTENT", DeviceName: "scratch"},
	})
	shard.monitorStep(state, now)

	now = now.Add(35 * time.Second)
	adjR, _, active := ledger.ApplyAndCount(regions, nil)
	if got := adjR[0].Metrics["SSD_TOTAL_GB"].Remaining; got != 500 {
		t.Fatalf("after scratch disk materialized + grace SSD_TOTAL_GB = %d, want 500", got)
	}
	if active["us-west8"] != 1 {
		t.Fatalf("active[us-west8] = %d, want 1 while shard still running", active["us-west8"])
	}
}
