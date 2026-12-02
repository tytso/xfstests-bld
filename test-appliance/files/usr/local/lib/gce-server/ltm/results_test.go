package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"thunk.org/gce-server/util/git"
	"thunk.org/gce-server/util/logging"
	"thunk.org/gce-server/util/server"

	"google.golang.org/api/compute/v1"
)

func setupRealSummaryTool(t *testing.T) {
	t.Helper()
	// Locate test-appliance/files relative to test-appliance/files/usr/local/lib/gce-server/ltm
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	filesRoot := filepath.Clean(filepath.Join(wd, "..", "..", "..", "..", ".."))
	pyPkg := filepath.Join(filesRoot, "usr", "lib", "python3", "dist-packages")
	pyPath := pyPkg + ":" + filepath.Join(pyPkg, "junitparser")

	origGen := genResultsSummaryPath
	origGenEnv := genResultsSummaryEnv
	origWorkDir := execWorkDir
	origReboots := resultsNoRebootsPath
	origRebootsEnv := resultsNoRebootsEnv

	genResultsSummaryPath = filepath.Join(filesRoot, "usr", "local", "bin", "gen_results_summary")
	genResultsSummaryEnv = map[string]string{"PYTHONPATH": pyPath}
	execWorkDir = wd
	resultsNoRebootsPath = filepath.Join(filesRoot, "usr", "local", "bin", "results_no_reboots")
	resultsNoRebootsEnv = map[string]string{"PYTHONPATH": pyPath}

	t.Cleanup(func() {
		genResultsSummaryPath = origGen
		genResultsSummaryEnv = origGenEnv
		execWorkDir = origWorkDir
		resultsNoRebootsPath = origReboots
		resultsNoRebootsEnv = origRebootsEnv
	})
}

func writeTestResultsXML(t *testing.T, path string, hostname string, cfg string, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="xfstests" hostname="%s" timestamp="2026-11-27T20:00:00+0000" time="10">
  <properties>
    <property name="TESTRUNID" value="ltm-test-aa"/>
    <property name="KERNEL" value="6.14.0"/>
    <property name="CMDLINE" value="-c %s -g quick"/>
    <property name="TESTCFG" value="%s"/>
  </properties>
%s
</testsuite>
`, hostname, cfg, cfg, body)
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestIsTestRunningStatus(t *testing.T) {
	preTest := []string{
		"",
		"waiting for launch",
		"launching",
		"failed to launch",
		"14:22 fetching config completed, gce_resolve_and_fetch_config returned 0",
		"14:22 fetching cert completed, gcs_cp returned 0",
		"14:22 do_kexec file found, using it",
		"14:22 kexec to test kernel",
		"14:22 kexec failed?!?",
		"14:22 disk setup",
		"14:22 setup complete",
		"14:22 warning: falling back to root gce_xfstests.config",
		"14:22 ext4/4k shutting down",
		"14:22 ext4/4k tests complete",
	}
	for _, s := range preTest {
		if isTestRunningStatus(s) {
			t.Errorf("isTestRunningStatus(%q) = true, want false", s)
		}
	}

	running := []string{
		"14:22 ext4/4k 0% generic/001",
		"14:22 ext4/4k --% generic/001",
		"14:22 ext4/4k 42% generic/475",
		"14:22 ext4:overlay/small 5% overlay/001",
		"14:22 ext4/4k already run",
	}
	for _, s := range running {
		if !isTestRunningStatus(s) {
			t.Errorf("isTestRunningStatus(%q) = false, want true", s)
		}
	}
}

func TestMissingConfigOldApplianceKeepsSerialAndReportsError(t *testing.T) {
	setupRealSummaryTool(t)

	dir := t.TempDir()
	log := logging.InitLogger(filepath.Join(dir, "run.log"))
	defer logging.CloseLog(log)

	unpackedAA := filepath.Join(dir, "results-ltm-t1-aa")
	writeTestResultsXML(t, filepath.Join(unpackedAA, "ext4", "results-4k", "results.xml"),
		"xfstests-ltm-t1-aa", "ext4/4k",
		`  <testcase classname="xfstests.global" name="generic/001" time="2"/>`)
	if err := os.WriteFile(filepath.Join(unpackedAA, "fstest-completed"), []byte("ext4/4k\n"), 0644); err != nil {
		t.Fatal(err)
	}
	serialAA := filepath.Join(dir, "aa.serial")
	if err := os.WriteFile(serialAA, []byte("serial console dump\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Shard ab has an unpacked directory with NO results.xml at all (old appliance).
	unpackedAB := filepath.Join(dir, "results-ltm-t1-ab")
	if err := os.MkdirAll(unpackedAB, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unpackedAB, "runtests.log"), []byte("Failed to run ./check -n -g bogus\n"), 0644); err != nil {
		t.Fatal(err)
	}
	serialAB := filepath.Join(dir, "ab.serial")
	if err := os.WriteFile(serialAB, []byte("ab serial dump\n"), 0644); err != nil {
		t.Fatal(err)
	}

	sharder := &ShardScheduler{
		testID:        "t1",
		origCmd:       "gce-xfstests ltm -c ext4/4k,xfs/4k,btrfs/4k -g quick",
		kernelVersion: "6.14.0",
		testResult:    server.DefaultResult,
		log:           log,
		logDir:        dir + "/",
		aggDir:        filepath.Join(dir, "agg") + "/",
		aggFile:       filepath.Join(dir, "results.ltm-t1"),
	}
	shardAA := &ShardWorker{
		sharder:            sharder,
		shardID:            "aa",
		name:               "xfstests-ltm-t1-aa",
		config:             "ext4/4k,xfs/4k",
		zone:               "us-central1-f",
		vmStatus:           "14:22 ext4/4k 100% generic/001",
		vmtestStart:        time.Now(),
		unpackedResultsDir: unpackedAA,
		serialOutputPath:   serialAA,
		log:                log.WithField("shardID", "aa"),
	}
	shardAB := &ShardWorker{
		sharder:            sharder,
		shardID:            "ab",
		name:               "xfstests-ltm-t1-ab",
		config:             "btrfs/4k",
		zone:               "us-central1-f",
		vmStatus:           "14:22 disk setup",
		vmtestStart:        time.Now(),
		unpackedResultsDir: unpackedAB,
		serialOutputPath:   serialAB,
		log:                log.WithField("shardID", "ab"),
	}
	sharder.shards = []*ShardWorker{shardAA, shardAB}

	// Simulate shard.finish() evaluation before serial removal.
	if keep := shardAA.evaluateUnpackedResults(unpackedAA, true); !keep {
		t.Fatal("expected shard aa serial log to be kept when xfs/4k is missing")
	}
	if keep := shardAB.evaluateUnpackedResults(unpackedAB, true); !keep {
		t.Fatal("expected shard ab serial log to be kept when no results.xml exists")
	}
	if shardAA.getResult() != server.Error || shardAB.getResult() != server.Error {
		t.Fatalf("expected server.Error for both shards, got aa=%v ab=%v", shardAA.getResult(), shardAB.getResult())
	}

	sharder.aggResults()
	sharder.createInfo()
	sharder.createRunStats()
	sharder.genResultsSummary()

	if sharder.getResult() != server.Error {
		t.Fatalf("expected sharder result Error, got %v", sharder.getResult())
	}
	if !sharder.failed {
		t.Fatal("expected sharder.failed == true")
	}
	if _, err := os.Stat(filepath.Join(sharder.aggDir, "aa.serial")); err != nil {
		t.Fatalf("expected aa.serial in aggDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sharder.aggDir, "ab.serial")); err != nil {
		t.Fatalf("expected ab.serial in aggDir: %v", err)
	}

	reportBytes, err := os.ReadFile(filepath.Join(sharder.aggDir, "report"))
	if err != nil {
		t.Fatalf("failed to read report: %v", err)
	}
	report := string(reportBytes)
	if !strings.Contains(report, "missing results: shard aa, config xfs/4k") {
		t.Errorf("expected missing xfs/4k line in report, got:\n%s", report)
	}
	if strings.Contains(report, "missing results: shard aa, config ext4/4k") {
		t.Errorf("unexpected missing ext4/4k line in report:\n%s", report)
	}
	if !strings.Contains(report, "missing results: shard ab, config btrfs/4k") {
		t.Errorf("expected missing btrfs/4k line in report, got:\n%s", report)
	}
}

func TestSetupErrorVsRequireFeatureSkip(t *testing.T) {
	setupRealSummaryTool(t)

	// Case 1: New appliance setup <error> -> keep serial, server.Error (NOT Pass!)
	dir1 := t.TempDir()
	log1 := logging.InitLogger(filepath.Join(dir1, "run.log"))
	defer logging.CloseLog(log1)

	unpacked1 := filepath.Join(dir1, "results-ltm-setup-err-aa")
	writeTestResultsXML(t, filepath.Join(unpacked1, "xfs", "results-4k", "results.xml"),
		"xfstests-ltm-setup-err-aa", "xfs/4k",
		`  <testcase classname="xfstests.global" name="setup" time="0"><error message="Failed to format /dev/vdd (exit status 1)" type="ConfigError"/></testcase>`)
	if err := os.WriteFile(filepath.Join(unpacked1, "fstest-completed"), []byte("xfs/4k\n"), 0644); err != nil {
		t.Fatal(err)
	}

	sharder1 := &ShardScheduler{
		testID:        "setup-err",
		origCmd:       "gce-xfstests ltm -c xfs/4k -g quick",
		kernelVersion: "6.14.0",
		log:           log1,
		logDir:        dir1 + "/",
		aggDir:        filepath.Join(dir1, "agg") + "/",
	}
	shard1 := &ShardWorker{
		sharder:            sharder1,
		shardID:            "aa",
		config:             "xfs/4k",
		vmStatus:           "14:22 disk setup",
		vmtestStart:        time.Now(),
		unpackedResultsDir: unpacked1,
		serialOutputPath:   filepath.Join(dir1, "aa.serial"),
		log:                log1.WithField("shardID", "aa"),
	}
	sharder1.shards = []*ShardWorker{shard1}

	if keep := shard1.evaluateUnpackedResults(unpacked1, true); !keep {
		t.Fatal("expected setup error to keep serial log")
	}
	sharder1.aggResults()
	sharder1.createInfo()
	sharder1.createRunStats()
	sharder1.genResultsSummary()

	if sharder1.getResult() != server.Error {
		t.Fatalf("expected setup error run to classify as server.Error (not Pass), got %v", sharder1.getResult())
	}
	if !sharder1.failed {
		t.Fatal("expected sharder1.failed == true for setup error")
	}
	rep1, err := os.ReadFile(filepath.Join(sharder1.aggDir, "report"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rep1), "xfs/4k: config did not run: Failed to format /dev/vdd (exit status 1)") {
		t.Errorf("expected config did not run line in report, got:\n%s", string(rep1))
	}

	// Case 2: Policy #2 REQUIRE_FEATURE <skipped> -> serial NOT kept, server.Pass, not failed
	dir2 := t.TempDir()
	log2 := logging.InitLogger(filepath.Join(dir2, "run.log"))
	defer logging.CloseLog(log2)

	unpacked2 := filepath.Join(dir2, "results-ltm-req-skip-aa")
	writeTestResultsXML(t, filepath.Join(unpacked2, "ext4", "results-4k", "results.xml"),
		"xfstests-ltm-req-skip-aa", "ext4/4k",
		`  <testcase classname="xfstests.global" name="generic/001" time="3"/>`)
	writeTestResultsXML(t, filepath.Join(unpacked2, "ext4", "results-encrypt", "results.xml"),
		"xfstests-ltm-req-skip-aa", "ext4/encrypt",
		`  <testcase classname="xfstests.global" name="setup" time="0"><skipped message="Kernel does not support encryption"/></testcase>`)
	if err := os.WriteFile(filepath.Join(unpacked2, "fstest-completed"), []byte("ext4/4k\next4/encrypt\n"), 0644); err != nil {
		t.Fatal(err)
	}

	sharder2 := &ShardScheduler{
		testID:        "req-skip",
		origCmd:       "gce-xfstests ltm -c ext4/4k,ext4/encrypt generic/001",
		kernelVersion: "6.14.0",
		log:           log2,
		logDir:        dir2 + "/",
		aggDir:        filepath.Join(dir2, "agg") + "/",
	}
	shard2 := &ShardWorker{
		sharder:            sharder2,
		shardID:            "aa",
		config:             "ext4/4k,ext4/encrypt",
		vmStatus:           "14:22 ext4/4k 100% generic/001",
		vmtestStart:        time.Now(),
		unpackedResultsDir: unpacked2,
		serialOutputPath:   filepath.Join(dir2, "aa.serial"),
		log:                log2.WithField("shardID", "aa"),
	}
	sharder2.shards = []*ShardWorker{shard2}

	if keep := shard2.evaluateUnpackedResults(unpacked2, true); keep {
		t.Fatal("expected clean REQUIRE_FEATURE skip NOT to require keeping serial log")
	}
	sharder2.aggResults()
	sharder2.createInfo()
	sharder2.createRunStats()
	sharder2.genResultsSummary()

	if sharder2.getResult() != server.Pass {
		t.Fatalf("expected REQUIRE_FEATURE skip run to classify as server.Pass, got %v", sharder2.getResult())
	}
	if sharder2.failed {
		t.Fatal("expected sharder2.failed == false for REQUIRE_FEATURE skip")
	}
	rep2, err := os.ReadFile(filepath.Join(sharder2.aggDir, "report"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rep2), "ext4/encrypt: skipped (Kernel does not support encryption)") {
		t.Errorf("expected skipped config line in report, got:\n%s", string(rep2))
	}
	if !strings.Contains(string(rep2), "Totals: 1 tests, 0 skipped, 0 failures, 0 errors") {
		t.Errorf("expected setup skip excluded from Totals test/skipped counts, got:\n%s", string(rep2))
	}
}

func TestHungShardManuallyAbortedPreAndPostTestStart(t *testing.T) {
	setupRealSummaryTool(t)

	// Subtest 1: Aborted AFTER tests started (single shard, .serial present, no tarball)
	t.Run("SingleShardAbortedMidTest", func(t *testing.T) {
		dir := t.TempDir()
		log := logging.InitLogger(filepath.Join(dir, "run.log"))
		defer logging.CloseLog(log)

		serialPath := filepath.Join(dir, "aa.serial")
		if err := os.WriteFile(serialPath, []byte("hung stack trace\n"), 0644); err != nil {
			t.Fatal(err)
		}

		sharder := &ShardScheduler{
			testID:        "abort-mid",
			origCmd:       "gce-xfstests ltm -c ext4/4k -g quick",
			kernelVersion: "6.14.0-rc1",
			bucketSubdir:  "results",
			log:           log,
			logDir:        dir + "/",
			logFile:       filepath.Join(dir, "run.log"),
			aggDir:        filepath.Join(dir, "agg") + "/",
			aggFile:       filepath.Join(dir, "results.ltm-abort-mid"),
		}
		shard := &ShardWorker{
			sharder:          sharder,
			shardID:          "aa",
			name:             "xfstests-ltm-abort-mid-aa",
			config:           "ext4/4k",
			vmStatus:         "launching",
			vmtestStart:      time.Now(),
			serialOutputPath: serialPath,
			log:              log.WithField("shardID", "aa"),
		}
		sharder.shards = []*ShardWorker{shard}

		runningStatus := "14:22 ext4/4k 42% generic/475"
		abortReason := "abort"
		shard.applyInstanceMetadata(&compute.Metadata{
			Items: []*compute.MetadataItems{
				{Key: "status", Value: &runningStatus},
				{Key: "shutdown_reason", Value: &abortReason},
			},
		}, shard.log)

		shard.handleMissingTarball()
		if shard.getResult() != server.Crash {
			t.Fatalf("expected mid-test abort -> server.Crash, got %v", shard.getResult())
		}

		sharder.aggResults()
		sharder.createInfo()
		sharder.createRunStats()
		sharder.genResultsSummary()

		if sharder.getResult() != server.Fail {
			t.Fatalf("expected sharder result server.Fail, got %v", sharder.getResult())
		}
		if !sharder.failed {
			t.Fatal("expected sharder.failed == true")
		}
		repBytes, err := os.ReadFile(filepath.Join(sharder.aggDir, "report"))
		if err != nil {
			t.Fatal(err)
		}
		rep := string(repBytes)
		for _, want := range []string{
			"TESTRUNID: ltm-abort-mid",
			"KERNEL:    6.14.0-rc1",
			"No test results were generated by any shard.",
			"missing results: shard aa, config ext4/4k (aborted (abort) at: 14:22 ext4/4k 42% generic/475)",
		} {
			if !strings.Contains(rep, want) {
				t.Errorf("report missing %q:\n%s", want, rep)
			}
		}

		// Verify packResults() does NOT panic when aggDir/results.xml does not exist.
		var uploaded []string
		origUpload := uploadFileOverride
		uploadFileOverride = func(localPath string, gsPath string) error {
			uploaded = append(uploaded, gsPath)
			return nil
		}
		defer func() { uploadFileOverride = origUpload }()

		sharder.packResults()
		if len(uploaded) != 1 || !strings.HasSuffix(uploaded[0], ".tar.xz") {
			t.Fatalf("expected only .tar.xz upload when results.xml absent, got %v", uploaded)
		}
		if _, err := os.Stat(sharder.aggFile + ".tar.xz"); !os.IsNotExist(err) {
			t.Fatalf("expected temporary .tar.xz to be removed, stat err=%v", err)
		}
	})

	// Subtest 2: Aborted BEFORE tests started (during disk setup, <60s so no .serial)
	t.Run("SingleShardAbortedBeforeTestsNoSerial", func(t *testing.T) {
		dir := t.TempDir()
		log := logging.InitLogger(filepath.Join(dir, "run.log"))
		defer logging.CloseLog(log)

		cmdLogPath := filepath.Join(dir, "aa.cmdlog")
		if err := os.WriteFile(cmdLogPath, []byte("Launching instance...\n"), 0644); err != nil {
			t.Fatal(err)
		}

		sharder := &ShardScheduler{
			testID:        "abort-pre",
			origCmd:       "gce-xfstests ltm -c ext4/4k -g quick",
			kernelVersion: "6.14.0-rc1",
			log:           log,
			logDir:        dir + "/",
			aggDir:        filepath.Join(dir, "agg") + "/",
		}
		shard := &ShardWorker{
			sharder:          sharder,
			shardID:          "aa",
			name:             "xfstests-ltm-abort-pre-aa",
			config:           "ext4/4k",
			vmStatus:         "launching",
			vmtestStart:      time.Now(),
			cmdLogPath:       cmdLogPath,
			serialOutputPath: filepath.Join(dir, "aa.serial"),
			log:              log.WithField("shardID", "aa"),
		}
		sharder.shards = []*ShardWorker{shard}

		preStatus := "14:22 disk setup"
		abortReason := "abort"
		shard.applyInstanceMetadata(&compute.Metadata{
			Items: []*compute.MetadataItems{
				{Key: "status", Value: &preStatus},
				{Key: "shutdown_reason", Value: &abortReason},
			},
		}, shard.log)

		shard.handleMissingTarball()
		if shard.getResult() != server.Error {
			t.Fatalf("expected pre-test abort -> server.Error, got %v", shard.getResult())
		}

		// Must NOT panic even when neither unpackedResultsDir nor .serial exists.
		sharder.aggResults()
		sharder.createInfo()
		sharder.createRunStats()
		sharder.genResultsSummary()

		if sharder.getResult() != server.Error {
			t.Fatalf("expected sharder result server.Error, got %v", sharder.getResult())
		}
		if _, err := os.Stat(filepath.Join(sharder.aggDir, "ltm_logs", "aa.cmdlog")); err != nil {
			t.Fatalf("expected aa.cmdlog copied into ltm_logs: %v", err)
		}
	})
}

func TestSoftHungShardManualStopPartialXML(t *testing.T) {
	setupRealSummaryTool(t)

	// Old appliance image uploaded a partial clean results.xml for ext4/1k (after ext4/4k completed),
	// without ext4/1k in fstest-completed and with shutdown_reason="manual stop".
	dir := t.TempDir()
	log := logging.InitLogger(filepath.Join(dir, "run.log"))
	defer logging.CloseLog(log)

	unpacked := filepath.Join(dir, "results-ltm-rm-old-aa")
	writeTestResultsXML(t, filepath.Join(unpacked, "ext4", "results-4k", "results.xml"),
		"xfstests-ltm-rm-old-aa", "ext4/4k",
		`  <testcase classname="xfstests.global" name="generic/001" time="2"/>`)
	writeTestResultsXML(t, filepath.Join(unpacked, "ext4", "results-1k", "results.xml"),
		"xfstests-ltm-rm-old-aa", "ext4/1k",
		`  <testcase classname="xfstests.global" name="generic/001" time="2"/>`)
	if err := os.WriteFile(filepath.Join(unpacked, "fstest-completed"), []byte("ext4/4k\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unpacked, "shutdown_reason"), []byte("manual stop\n"), 0644); err != nil {
		t.Fatal(err)
	}

	sharder := &ShardScheduler{
		testID:        "rm-old",
		origCmd:       "gce-xfstests ltm -c ext4/4k,ext4/1k -g quick",
		kernelVersion: "6.14.0",
		log:           log,
		logDir:        dir + "/",
		aggDir:        filepath.Join(dir, "agg") + "/",
	}
	shard := &ShardWorker{
		sharder:            sharder,
		shardID:            "aa",
		config:             "ext4/4k,ext4/1k",
		vmStatus:           "14:22 ext4/1k 50% generic/475",
		testsStarted:       true,
		vmtestStart:        time.Now(),
		unpackedResultsDir: unpacked,
		serialOutputPath:   filepath.Join(dir, "aa.serial"),
		log:                log.WithField("shardID", "aa"),
	}
	sharder.shards = []*ShardWorker{shard}

	if keep := shard.evaluateUnpackedResults(unpacked, true); !keep {
		t.Fatal("expected incomplete/manual-stop shard to keep serial log")
	}
	if shard.getResult() != server.Crash {
		t.Fatalf("expected mid-test manual stop -> server.Crash, got %v", shard.getResult())
	}

	sharder.aggResults()
	sharder.createInfo()
	sharder.createRunStats()
	sharder.genResultsSummary()

	if sharder.getResult() != server.Fail {
		t.Fatalf("expected sharder result server.Fail (not Pass!), got %v", sharder.getResult())
	}
	if !sharder.failed {
		t.Fatal("expected sharder.failed == true")
	}
	rep, err := os.ReadFile(filepath.Join(sharder.aggDir, "report"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rep), "incomplete results: shard aa, config ext4/1k (shutdown_reason: manual stop)") {
		t.Errorf("expected incomplete ext4/1k line in report, got:\n%s", string(rep))
	}
	if strings.Contains(string(rep), "incomplete results: shard aa, config ext4/4k") {
		t.Errorf("ext4/4k completed cleanly and must not be marked incomplete:\n%s", string(rep))
	}

	// New appliance: soft-hung VM stopped BEFORE tests started (tarball with shutdown_reason, no XML) -> server.Error
	dir2 := t.TempDir()
	unpacked2 := filepath.Join(dir2, "results-ltm-rm-pre-aa")
	if err := os.MkdirAll(unpacked2, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unpacked2, "shutdown_reason"), []byte("manual stop\n"), 0644); err != nil {
		t.Fatal(err)
	}
	shard2 := &ShardWorker{
		sharder:            sharder,
		shardID:            "ab",
		config:             "ext4/4k",
		vmStatus:           "14:22 disk setup",
		testsStarted:       false,
		vmtestStart:        time.Now(),
		unpackedResultsDir: unpacked2,
		log:                log.WithField("shardID", "ab"),
	}
	if keep := shard2.evaluateUnpackedResults(unpacked2, true); !keep {
		t.Fatal("expected pre-test manual stop to keep serial log")
	}
	if shard2.getResult() != server.Error {
		t.Fatalf("expected pre-test manual stop -> server.Error, got %v", shard2.getResult())
	}
}

func TestFlakesTenFailuresAndRuntimeErrorClassification(t *testing.T) {
	setupRealSummaryTool(t)

	// 1. Flaky-only run (1/4 failures): Policy #3 -> sharder.testResult == server.Fail, report.failed NOT set
	t.Run("FlakyOnlyIsFailForBisect", func(t *testing.T) {
		dir := t.TempDir()
		log := logging.InitLogger(filepath.Join(dir, "run.log"))
		defer logging.CloseLog(log)

		unpacked := filepath.Join(dir, "results-ltm-flake-aa")
		body := `
  <testcase classname="xfstests.global" name="generic/001" time="1"><failure message="bad" type="TestFail"/></testcase>
  <testcase classname="xfstests.global" name="generic/001" time="1"/>
  <testcase classname="xfstests.global" name="generic/001" time="1"/>
  <testcase classname="xfstests.global" name="generic/001" time="1"/>`
		writeTestResultsXML(t, filepath.Join(unpacked, "ext4", "results-4k", "results.xml"),
			"xfstests-ltm-flake-aa", "ext4/4k", body)
		if err := os.WriteFile(filepath.Join(unpacked, "fstest-completed"), []byte("ext4/4k\n"), 0644); err != nil {
			t.Fatal(err)
		}

		sharder := &ShardScheduler{
			testID:        "flake",
			origCmd:       "gce-xfstests ltm -c ext4/4k generic/001",
			kernelVersion: "6.14.0",
			log:           log,
			logDir:        dir + "/",
			aggDir:        filepath.Join(dir, "agg") + "/",
		}
		sharder.shards = []*ShardWorker{{
			sharder:            sharder,
			shardID:            "aa",
			config:             "ext4/4k",
			vmtestStart:        time.Now(),
			unpackedResultsDir: unpacked,
			log:                log.WithField("shardID", "aa"),
		}}

		sharder.aggResults()
		sharder.createInfo()
		sharder.createRunStats()
		sharder.genResultsSummary()

		if sharder.getResult() != server.Fail {
			t.Fatalf("expected flaky run -> server.Fail for bisect, got %v", sharder.getResult())
		}
		if sharder.failed {
			t.Fatal("expected sharder.failed == false for flake-only run (report.failed uses flake=False)")
		}
	})

	// 2. Regression for "10 failures" substring bug (previously matched "0 failures" -> Pass!)
	t.Run("TenFailuresClassifiedAsFail", func(t *testing.T) {
		dir := t.TempDir()
		log := logging.InitLogger(filepath.Join(dir, "run.log"))
		defer logging.CloseLog(log)

		var cases strings.Builder
		for i := 1; i <= 10; i++ {
			fmt.Fprintf(&cases, `  <testcase classname="xfstests.global" name="generic/%03d" time="1"><failure message="failed" type="TestFail"/></testcase>`+"\n", i)
		}
		unpacked := filepath.Join(dir, "results-ltm-ten-aa")
		writeTestResultsXML(t, filepath.Join(unpacked, "ext4", "results-4k", "results.xml"),
			"xfstests-ltm-ten-aa", "ext4/4k", cases.String())
		if err := os.WriteFile(filepath.Join(unpacked, "fstest-completed"), []byte("ext4/4k\n"), 0644); err != nil {
			t.Fatal(err)
		}

		sharder := &ShardScheduler{
			testID:        "ten",
			origCmd:       "gce-xfstests ltm -c ext4/4k -g quick",
			kernelVersion: "6.14.0",
			log:           log,
			logDir:        dir + "/",
			aggDir:        filepath.Join(dir, "agg") + "/",
		}
		sharder.shards = []*ShardWorker{{
			sharder:            sharder,
			shardID:            "aa",
			config:             "ext4/4k",
			vmtestStart:        time.Now(),
			unpackedResultsDir: unpacked,
			log:                log.WithField("shardID", "aa"),
		}}

		sharder.aggResults()
		sharder.createInfo()
		sharder.createRunStats()
		sharder.genResultsSummary()

		if sharder.getResult() != server.Fail {
			t.Fatalf("expected 10 failures -> server.Fail, got %v", sharder.getResult())
		}
		if !sharder.failed {
			t.Fatal("expected sharder.failed == true for 10 failures")
		}
	})

	// 3. Timeout/crash runtime <error> with 0 failures -> server.Fail
	t.Run("TimeoutWithZeroFailuresIsFail", func(t *testing.T) {
		dir := t.TempDir()
		log := logging.InitLogger(filepath.Join(dir, "run.log"))
		defer logging.CloseLog(log)

		unpacked := filepath.Join(dir, "results-ltm-to-aa")
		body := `
  <testcase classname="xfstests.global" name="generic/001" time="1"/>
  <testcase classname="xfstests.global" name="generic/002" time="0"><error message="Test interrupted (Timeout)" type="TestFail"/></testcase>
  <testcase classname="xfstests.global" name="timeout" time="0"><error message="Test VM timed out (Timeout)" type="TestFail"/></testcase>`
		writeTestResultsXML(t, filepath.Join(unpacked, "ext4", "results-4k", "results.xml"),
			"xfstests-ltm-to-aa", "ext4/4k", body)
		if err := os.WriteFile(filepath.Join(unpacked, "fstest-completed"), []byte(""), 0644); err != nil {
			t.Fatal(err)
		}

		sharder := &ShardScheduler{
			testID:        "to",
			origCmd:       "gce-xfstests ltm -c ext4/4k -g quick",
			kernelVersion: "6.14.0",
			log:           log,
			logDir:        dir + "/",
			aggDir:        filepath.Join(dir, "agg") + "/",
		}
		sharder.shards = []*ShardWorker{{
			sharder:            sharder,
			shardID:            "aa",
			config:             "ext4/4k",
			vmtestStart:        time.Now(),
			unpackedResultsDir: unpacked,
			log:                log.WithField("shardID", "aa"),
		}}

		sharder.aggResults()
		sharder.createInfo()
		sharder.createRunStats()
		sharder.genResultsSummary()

		if sharder.getResult() != server.Fail {
			t.Fatalf("expected timeout error with 0 failures -> server.Fail, got %v", sharder.getResult())
		}
		if !sharder.failed {
			t.Fatal("expected sharder.failed == true")
		}
	})
}

func TestDefaultResultUpgradedToErrorOnBisectAndWatcher(t *testing.T) {
	resetWatcherGlobals(t)

	sharder := &ShardScheduler{
		testID:     "bisect-1234abcd",
		testResult: server.DefaultResult,
		testRequest: server.TaskRequest{
			ExtraOptions: &server.InternalOptions{
				TestID:    "bisect-1234abcd",
				Requester: server.KCSBisectStep,
			},
		},
	}
	req, err := sharder.bisectReportRequest()
	if err != nil {
		t.Fatal(err)
	}
	if req.ExtraOptions.TestResult != server.Error {
		t.Fatalf("expected DefaultResult upgraded to server.Error for bisect, got %v", req.ExtraOptions.TestResult)
	}

	repoURL, _, _ := initLocalOriginRepo(t)
	remote, err := git.NewRemoteRepository(repoURL, "main")
	if err != nil {
		t.Fatal(err)
	}
	w := newTestGitWatcher(t, "watch-err", repoURL, remote)
	defer w.Clean()
	watcherLock.Lock()
	watcherMap[w.testID] = w
	watcherLock.Unlock()
	childID := w.recordNewBuild("1234567890abcdef")

	sharderW := &ShardScheduler{
		testID:     childID,
		testResult: server.DefaultResult,
	}
	sharderW.sendWatcherResult()
	if got := w.Info().Tests[0].Status; got != "error" {
		t.Fatalf("expected watcher status 'error' on DefaultResult unwind, got %q", got)
	}
}

func TestLaunchFailureAndResetTimeout(t *testing.T) {
	setupRealSummaryTool(t)

	t.Run("LaunchFailureSetsErrorCopiesCmdlogAndReportsMissing", func(t *testing.T) {
		dir := t.TempDir()
		log := logging.InitLogger(filepath.Join(dir, "run.log"))
		defer logging.CloseLog(log)

		sharder := &ShardScheduler{
			testID:        "launch-fail",
			origCmd:       "gce-xfstests ltm -c ext4/4k,xfs/4k -g quick",
			kernelVersion: "6.14.0",
			log:           log,
			logDir:        dir + "/",
			aggDir:        filepath.Join(dir, "agg") + "/",
		}
		shard := &ShardWorker{
			sharder:          sharder,
			shardID:          "aa",
			name:             "xfstests-ltm-launch-fail-aa",
			config:           "ext4/4k,xfs/4k",
			zone:             "us-central1-f",
			args:             []string{"/bin/sh", "-c", "echo 'ERROR: quota exceeded' >&2; exit 1"},
			cmdLogPath:       filepath.Join(dir, "aa.cmdlog"),
			serialOutputPath: filepath.Join(dir, "aa.serial"),
			vmtestStart:      time.Now(),
			log:              log.WithField("shardID", "aa"),
		}
		sharder.shards = []*ShardWorker{shard}

		var wg sync.WaitGroup
		wg.Add(1)
		shard.Run(&wg)
		wg.Wait()

		if shard.getResult() != server.Error {
			t.Fatalf("expected launch failure -> server.Error, got %v", shard.getResult())
		}
		if shard.getStatus() != "failed to launch" {
			t.Fatalf("expected status 'failed to launch', got %q", shard.getStatus())
		}

		sharder.aggResults()
		sharder.createInfo()
		sharder.createRunStats()
		sharder.genResultsSummary()

		if sharder.getResult() != server.Error {
			t.Fatalf("expected sharder result server.Error, got %v", sharder.getResult())
		}
		if !sharder.failed {
			t.Fatal("expected sharder.failed == true")
		}
		cmdlog, err := os.ReadFile(filepath.Join(sharder.aggDir, "ltm_logs", "aa.cmdlog"))
		if err != nil {
			t.Fatalf("expected ltm_logs/aa.cmdlog: %v", err)
		}
		if !strings.Contains(string(cmdlog), "quota exceeded") {
			t.Errorf("expected quota error in aa.cmdlog, got: %q", string(cmdlog))
		}
		rep, err := os.ReadFile(filepath.Join(sharder.aggDir, "report"))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"missing results: shard aa, config ext4/4k (failed to launch)",
			"missing results: shard aa, config xfs/4k (failed to launch)",
		} {
			if !strings.Contains(string(rep), want) {
				t.Errorf("report missing %q:\n%s", want, string(rep))
			}
		}
	})

	t.Run("ResetTimeoutShutsDownUnlessKeepDeadVMAndSetsHang", func(t *testing.T) {
		dir := t.TempDir()
		log := logging.InitLogger(filepath.Join(dir, "run.log"))
		defer logging.CloseLog(log)

		var shutdownCalls []string
		origShutdown := shutdownOnTimeoutOverride
		shutdownOnTimeoutOverride = func(s *ShardWorker, metadata *compute.Metadata, reason string) {
			shutdownCalls = append(shutdownCalls, s.shardID+":"+reason)
		}
		defer func() { shutdownOnTimeoutOverride = origShutdown }()

		sharder := &ShardScheduler{
			testID:        "reset-hang",
			origCmd:       "gce-xfstests ltm -c ext4/4k -g quick",
			kernelVersion: "6.14.0",
			keepDeadVM:    false,
			log:           log,
			logDir:        dir + "/",
			aggDir:        filepath.Join(dir, "agg") + "/",
		}
		shard := &ShardWorker{
			sharder:          sharder,
			shardID:          "aa",
			config:           "ext4/4k",
			vmStatus:         "14:22 ext4/4k 50% generic/475",
			vmtestStart:      time.Now(),
			serialOutputPath: filepath.Join(dir, "aa.serial"),
			log:              log.WithField("shardID", "aa"),
		}
		sharder.shards = []*ShardWorker{shard}

		shard.handleResetTimeout(&compute.Metadata{})
		if len(shutdownCalls) != 1 || shutdownCalls[0] != "aa:LTM detected test hang after reset" {
			t.Fatalf("expected shutdown call on reset timeout, got %v", shutdownCalls)
		}
		if shard.getResult() != server.Hang {
			t.Fatalf("expected server.Hang, got %v", shard.getResult())
		}
		shard.handleMissingTarball()
		if shard.getResult() != server.Hang {
			t.Fatalf("handleMissingTarball must not clobber server.Hang, got %v", shard.getResult())
		}

		sharder.aggResults()
		sharder.createInfo()
		sharder.createRunStats()
		sharder.genResultsSummary()
		if sharder.getResult() != server.Fail {
			t.Fatalf("expected server.Hang -> sharder server.Fail, got %v", sharder.getResult())
		}

		// With keepDeadVM=true, shutdownOnTimeout must NOT be invoked, but Hang is still recorded.
		shutdownCalls = nil
		sharder.keepDeadVM = true
		shard2 := &ShardWorker{
			sharder:     sharder,
			shardID:     "ab",
			config:      "xfs/4k",
			vmtestStart: time.Now(),
			log:         log.WithField("shardID", "ab"),
		}
		shard2.handleResetTimeout(&compute.Metadata{})
		if len(shutdownCalls) != 0 {
			t.Fatalf("expected no shutdown when keepDeadVM=true, got %v", shutdownCalls)
		}
		if shard2.getResult() != server.Hang {
			t.Fatalf("expected server.Hang with keepDeadVM=true, got %v", shard2.getResult())
		}
	})
}

func TestShardPercentAndState(t *testing.T) {
	cases := []struct {
		name     string
		config   string
		status   string
		done     bool
		wantPct  int
		wantStat string
	}{
		{"empty", "ext4/4k", "", false, 0, "pending"},
		{"waiting", "ext4/4k", "waiting for launch", false, 0, "pending"},
		{"launching", "ext4/4k", "launching", false, 0, "launching"},
		{"disk_setup", "ext4/4k", "14:22 disk setup", false, 0, "running"},
		{"terminated", "ext4/4k", "terminated", false, 0, "running"},
		{"single_dash_pct", "ext4/4k", "14:22 ext4/4k --% generic/001", false, 0, "running"},
		{"single_0_pct", "ext4/4k", "14:22 ext4/4k 0% generic/001", false, 0, "running"},
		{"single_42_pct", "ext4/4k", "14:22 ext4/4k 42% generic/475", false, 42, "running"},
		{"single_100_pct", "ext4/4k", "14:22 ext4/4k 100% generic/999", false, 100, "running"},
		{"single_already_run", "ext4/4k", "14:22 ext4/4k already run", false, 100, "running"},
		{"multi_first_half", "ext4/4k,ext4/1k", "14:22 ext4/4k 50% generic/013", false, 25, "running"},
		{"multi_first_already_run", "ext4/4k,ext4/1k", "14:22 ext4/4k already run", false, 50, "running"},
		{"multi_second_dash", "ext4/4k,ext4/1k", "14:22 ext4/1k --% generic/001", false, 50, "running"},
		{"multi_second_half", "ext4/4k,ext4/1k", "14:22 ext4/1k 50% generic/475", false, 75, "running"},
		{"multi_third_full", "ext4/4k,ext4/1k,ext4/encrypt", "14:22 ext4/encrypt 100% generic/999", false, 100, "running"},
		{"unknown_cfg_fallback", "ext4/4k,ext4/1k", "14:22 ext4:overlay/small 60% overlay/001", false, 60, "running"},
		{"clamped_over_100", "ext4/4k", "14:22 ext4/4k 150% generic/001", false, 100, "running"},
		{"non_numeric_pct", "ext4/4k", "14:22 ext4/4k xx% generic/001", false, 0, "running"},
		{"done_overrides_launching", "ext4/4k", "failed to launch", true, 100, "done"},
		{"done_overrides_running", "ext4/4k", "14:22 ext4/4k 30% generic/001", true, 100, "done"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shardPercent(tc.config, tc.status, tc.done); got != tc.wantPct {
				t.Errorf("shardPercent(%q, %q, %v) = %d, want %d", tc.config, tc.status, tc.done, got, tc.wantPct)
			}
			if got := shardState(tc.status, tc.done); got != tc.wantStat {
				t.Errorf("shardState(%q, %v) = %q, want %q", tc.status, tc.done, got, tc.wantStat)
			}
		})
	}
}

func TestSharderPercentAndMonotonicShardWorker(t *testing.T) {
	if got := sharderPercent(nil); got != 0 {
		t.Fatalf("sharderPercent(nil) = %d, want 0", got)
	}

	// Equal single-config shards: (0 + 62 + 100) / 3 = 54.
	got := sharderPercent([]server.ShardInfo{
		{Config: "ext4/4k", Percent: 0},
		{Config: "ext4/1k", Percent: 62},
		{Config: "ext4/encrypt", Percent: 100},
	})
	if got != 54 {
		t.Fatalf("equal-weight sharderPercent = %d, want 54", got)
	}

	// Weighted multi-config shards: (50*3 + 100*1) / 4 = 62.
	got = sharderPercent([]server.ShardInfo{
		{Config: "ext4/4k,ext4/1k,ext4/encrypt", Percent: 50},
		{Config: "xfs/4k", Percent: 100},
	})
	if got != 62 {
		t.Fatalf("weighted sharderPercent = %d, want 62", got)
	}

	// Monotonic high-water mark across VM reset / status regression.
	sharder := &ShardScheduler{
		testID:        "pct-test",
		origCmd:       "-c ext4/4k,ext4/1k -g quick",
		kernelVersion: "6.14.0",
	}
	shardA := &ShardWorker{
		sharder:     sharder,
		shardID:     "aa",
		config:      "ext4/4k",
		vmStatus:    "launching",
		vmtestStart: time.Now(),
	}
	shardB := &ShardWorker{
		sharder:     sharder,
		shardID:     "ab",
		config:      "ext4/1k",
		vmStatus:    "launching",
		vmtestStart: time.Now(),
	}
	sharder.shards = []*ShardWorker{shardA, shardB}

	if info := sharder.Info(); info.Percent != 0 {
		t.Fatalf("initial sharder.Info().Percent = %d, want 0", info.Percent)
	}

	s1 := "14:22 ext4/4k 60% generic/475"
	shardA.applyInstanceMetadata(&compute.Metadata{
		Items: []*compute.MetadataItems{{Key: "status", Value: &s1}},
	}, nil)
	if info := shardA.Info(); info.Percent != 60 || info.State != "running" {
		t.Fatalf("after 60%%: got percent=%d state=%q, want 60 running", info.Percent, info.State)
	}

	// Simulate VM reset returning to disk setup: percent must not regress.
	sReset := "14:30 disk setup"
	shardA.applyInstanceMetadata(&compute.Metadata{
		Items: []*compute.MetadataItems{{Key: "status", Value: &sReset}},
	}, nil)
	if info := shardA.Info(); info.Percent != 60 {
		t.Fatalf("after reset to disk setup: got percent=%d, want 60", info.Percent)
	}

	// Simulate completing shard B while shard A is at 60%: overall = (60+100)/2 = 80%.
	shardB.markDone()
	if info := shardB.Info(); info.Percent != 100 || info.State != "done" {
		t.Fatalf("after markDone: got percent=%d state=%q, want 100 done", info.Percent, info.State)
	}
	if info := sharder.Info(); info.Percent != 80 {
		t.Fatalf("sharder.Info().Percent = %d, want 80", info.Percent)
	}
}

func intPtr(v int) *int { return &v }

func TestEnrichBisectorProgress(t *testing.T) {
	sharders := []server.SharderInfo{
		{ID: "b5-aaaa1111", Percent: 50},
		{ID: "b5-bbbb2222", Percent: 100},
		{ID: "b5-cccc3333", Percent: 25},
	}

	bisectors := []server.BisectorInfo{
		// Step 1 of 5 (done=0, left=4), child at 50% -> (0 + 50) / 5 = 10%.
		{ID: "b1", CurrentTestID: "b5-aaaa1111", StepsDone: 0, StepsLeft: intPtr(4)},
		// Step 1 of 5, still building (no child sharder) -> 0%.
		{ID: "b2", CurrentTestID: "b2-missing", StepsDone: 0, StepsLeft: intPtr(4)},
		// Step 2 of 5 (done=1, left=3), child at 100% -> (100 + 100) / 5 = 40%.
		{ID: "b3", CurrentTestID: "b5-bbbb2222", StepsDone: 1, StepsLeft: intPtr(3)},
		// Step 5 of 5 (done=4, left=0), child at 25% -> (400 + 25) / 5 = 85%.
		{ID: "b4", CurrentTestID: "b5-cccc3333", StepsDone: 4, StepsLeft: intPtr(0)},
		// Merge-base check / initializing on new KCS (StepsLeft nil, done=0, current set) -> 0%.
		{ID: "b5", CurrentTestID: "b5-mergebase", StepsDone: 0, StepsLeft: nil},
		// Old KCS without StepsLeft/CurrentTestID/Tests/Percent -> nil (rendered as "?").
		{ID: "b6", StepsDone: 0, StepsLeft: nil},
	}

	enrichBisectorProgress(bisectors, sharders)

	want := []*int{intPtr(10), intPtr(0), intPtr(40), intPtr(85), intPtr(0), nil}
	for i, b := range bisectors {
		if want[i] == nil {
			if b.Percent != nil {
				t.Errorf("%s: got Percent=%d, want nil", b.ID, *b.Percent)
			}
			continue
		}
		if b.Percent == nil || *b.Percent != *want[i] {
			t.Errorf("%s: got Percent=%v, want %d", b.ID, b.Percent, *want[i])
		}
	}
}

func TestGenResultsSummaryTestDirWarningFallbackAndNoDup(t *testing.T) {
	setupRealSummaryTool(t)

	// Subtest 1: Shard dies without results.xml after emitting kind=warn ->
	// aggDir/report includes TEST_DIR warning in problemLines.
	t.Run("MissingResultsIncludesSerialWarning", func(t *testing.T) {
		dir := t.TempDir()
		log := logging.InitLogger(filepath.Join(dir, "run.log"))
		defer logging.CloseLog(log)

		sharder := &ShardScheduler{
			testID:        "td-miss",
			origCmd:       "gce-xfstests ltm -c xfs/v4 -g auto",
			kernelVersion: "6.14.0",
			log:           log,
			logDir:        dir + "/",
			aggDir:        filepath.Join(dir, "agg") + "/",
		}
		shard := &ShardWorker{
			sharder:           sharder,
			shardID:           "aa",
			name:              "xfstests-ltm-td-miss-aa",
			config:            "xfs/v4",
			vmStatus:          "14:24 xfs/v4 50% xfs/525",
			testsStarted:      true,
			sawTestDirWarning: true,
			testDirWarnings:   []string{"14:24 xfs/v4 TEST_DIR enospc (avail=0KiB used=8192000KiB total=8192000KiB before xfs/525)"},
			log:               log.WithField("shardID", "aa"),
		}
		sharder.shards = []*ShardWorker{shard}
		if err := os.MkdirAll(sharder.aggDir, 0755); err != nil {
			t.Fatal(err)
		}
		shard.handleMissingTarball()
		sharder.genResultsSummary()

		repBytes, err := os.ReadFile(filepath.Join(sharder.aggDir, "report"))
		if err != nil {
			t.Fatal(err)
		}
		rep := string(repBytes)
		if !strings.Contains(rep, "TEST_DIR warning: shard aa: 14:24 xfs/v4 TEST_DIR enospc") {
			t.Fatalf("expected TEST_DIR warning fallback in report:\n%s", rep)
		}
	})

	// Subtest 2: Shard produced results.xml + test-dir-usage -> gen_results_summary
	// renders the per-config banner and sharder does NOT duplicate it in problemLines.
	t.Run("PresentResultsDoesNotDuplicateSerialWarning", func(t *testing.T) {
		dir := t.TempDir()
		log := logging.InitLogger(filepath.Join(dir, "run.log"))
		defer logging.CloseLog(log)

		aggDir := filepath.Join(dir, "agg") + "/"
		resDir := filepath.Join(aggDir, "aa", "xfs", "results-v4")
		writeTestResultsXML(t, filepath.Join(resDir, "results.xml"),
			"xfstests-ltm-td-ok-aa", "xfs/v4",
			`  <testcase classname="xfstests.global" name="xfs/525" time="2"><failure message="enospc"/></testcase>`)
		if err := os.WriteFile(filepath.Join(resDir, "test-dir-usage"),
			[]byte("1000 xfs/525 enospc total=8192000 used=8192000 avail=0\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(aggDir, "aa", "fstest-completed"),
			[]byte("xfs/v4\n"), 0644); err != nil {
			t.Fatal(err)
		}

		sharder := &ShardScheduler{
			testID:        "td-ok",
			origCmd:       "gce-xfstests ltm -c xfs/v4 -g auto",
			kernelVersion: "6.14.0",
			log:           log,
			logDir:        dir + "/",
			aggDir:        aggDir,
		}
		shard := &ShardWorker{
			sharder:           sharder,
			shardID:           "aa",
			name:              "xfstests-ltm-td-ok-aa",
			config:            "xfs/v4",
			vmStatus:          "finished",
			testsStarted:      true,
			sawTestDirWarning: true,
			testDirWarnings:   []string{"14:24 xfs/v4 TEST_DIR enospc (avail=0KiB used=8192000KiB total=8192000KiB before xfs/525)"},
			log:               log.WithField("shardID", "aa"),
		}
		sharder.shards = []*ShardWorker{shard}
		sharder.createRunStats()
		sharder.genResultsSummary()

		repBytes, err := os.ReadFile(filepath.Join(aggDir, "report"))
		if err != nil {
			t.Fatal(err)
		}
		rep := string(repBytes)
		if !strings.Contains(rep, "** WARNING: TEST_DIR health probe failed: enospc") {
			t.Fatalf("expected gen_results_summary banner in report:\n%s", rep)
		}
		if strings.Contains(rep, "TEST_DIR warning: shard aa:") {
			t.Fatalf("unexpected duplicate serial TEST_DIR warning in report:\n%s", rep)
		}
	})
}
