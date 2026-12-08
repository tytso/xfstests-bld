/*
ShardWorker launches, monitors and collects results from a single
gce-xfstests run.

A shard is created and configured by a sharder only. It make a call to
the gce-xfstests scripts on start, and then waits for the test to
finish by checking the VM status periodically. After the test
finishes, the shard calls the scripts again to fetch the test result
files from GCS and unpacks them to a local directory.
*/
package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"thunk.org/gce-server/util/check"
	"thunk.org/gce-server/util/gcp"
	"thunk.org/gce-server/util/server"

	"github.com/sirupsen/logrus"
	"google.golang.org/api/compute/v1"
)

// shardGCEClient is the subset of *gcp.Service used by ShardWorker, allowing
// deterministic offline unit tests of the monitoring loop.
type shardGCEClient interface {
	GetInstanceInfo(projID string, zone string, instance string) (*compute.Instance, error)
	GetSerialPortOutput(projID string, zone string, instance string, start int64) (*compute.SerialPortOutput, error)
	StartVM(projID string, zone string, instance string) error
	ResetVM(projID string, zone string, instance string) error
	SetMetadata(projID string, zone string, instance string, metadata *compute.Metadata) error
	SetDiskAutoDelete(projID string, zone string, instance string, deviceName string, autoDelete bool) error
	DeleteInstance(projID string, zone string, instance string) error
	GetFileNames(prefix string) ([]string, error)
	DeleteFiles(prefix string) (int, error)
}

var _ shardGCEClient = (*gcp.Service)(nil)

type shardEventRecord struct {
	When    time.Time
	Summary string
}

type activeAnomalyState struct {
	kind          AnomalyKind
	firstSeen     time.Time
	rawLine       string
	config        string
	testName      string
	sawBootBanner bool
}

type monitorState struct {
	monitorStart time.Time
	offset       int64
	scanner      SerialScanner

	activeAnomaly          *activeAnomalyState
	immediateResetPending  bool
	immediateResetReason   string
	immediateResetConfig   string
	immediateResetTest     string
	immediateResetProgress string

	panicsWithoutTest          int
	resetsWithoutTest          int
	testIncidentCounts         map[string]int
	countedCurrentTestIncident bool
	bootCount                  int

	seenTestsConfig          string
	seenTestsInConfig        map[string]bool
	postIncidentResumeActive bool
	postIncidentConfig       string
	postIncidentProgress     int
	postIncidentHasProgress  bool
	resumeLoopReplayed       map[string]bool
}

// ShardWorker manages a single test VM.
type ShardWorker struct {
	mu          sync.RWMutex
	sharder     *ShardScheduler
	gceOverride shardGCEClient
	shardID     string
	name        string
	zone        string
	config        string
	req           ResourceReq
	quotaLedger   *quotaLedger
	reservationID uint64
	args          []string
	vmTimeout   bool

	vmStatus           string
	lastMetaStatus     string
	lastKmsgTest       string
	serialEventsSeen   bool
	currentConfig      string
	currentTest        string
	currentProgress    string
	kernelFlavor       string
	flavorObserved     bool
	currentTimeout     time.Duration
	currentTimeoutSrc  string
	sawKernelAnomaly   bool
	sawTestDirWarning  bool
	testDirWarnings    []string
	lastAnomalySummary string
	eventHistory       []shardEventRecord

	vmtestStart    time.Time
	testResult     server.ResultType
	vmReset        bool
	vmTerminated   bool
	vmTermTime     time.Time
	vmTermInterval time.Duration
	seenRunning    bool
	testsStarted   bool
	done           bool
	maxPercent     int
	shutdownReason string

	resultsInspected  bool
	missingConfigs    []string
	incompleteConfigs []string
	setupErrors       map[string]string
	xmlSummary        shardResultsInspection

	log                *logrus.Entry
	logPath            string
	cmdLogPath         string
	serialOutputPath   string
	resultsName        string
	unpackedResultsDir string

	abortDeleteOnce sync.Once
}

var (
	resultsNoRebootsPath      = "/usr/local/bin/results_no_reboots"
	resultsNoRebootsEnv       = map[string]string{}
	shutdownOnTimeoutOverride func(shard *ShardWorker, metadata *compute.Metadata, reason string)
	metadataSettleDelay       = 1 * time.Second
)

const (
	noStatusTimeout                 = 10 * time.Minute
	monitorInterval                 = 30 * time.Second
	restartIntervalMin              = 1 * time.Minute
	restartIntervalMax              = 60 * time.Minute
	resetTimeout                    = 10 * time.Minute
	gsInterval                      = 10 * time.Second
	maxAttempts                     = 5
	maxSerialChunksPerTick          = 4
	serialDrainChunkThreshold       = 512 * 1024
	maxConsecutivePanicsWithoutTest = 3
	maxConsecutiveResetsWithoutTest = 3
	maxSameTestStuckIncidents       = 5
	maxResumeLoopReplayedTests      = 3
	maxShardEventRecords            = 20
)

// NewShardWorker constructs a new shard, requested by the sharder
func NewShardWorker(sharder *ShardScheduler, shardID string, config string, zone string, req ResourceReq) *ShardWorker {
	logPath := sharder.logDir + shardID
	shard := ShardWorker{
		sharder:   sharder,
		shardID:   shardID,
		name:      fmt.Sprintf("xfstests-ltm-%s-%s", sharder.testID, shardID),
		zone:      zone,
		config:    config,
		req:       req,
		args:      []string{},
		vmTimeout: false,

		vmStatus:     "waiting for launch",
		vmtestStart:  time.Now(),
		testResult:   server.DefaultResult,
		vmReset:      false,
		vmTerminated: false,

		log:                sharder.log.WithField("shardID", shardID),
		logPath:            logPath,
		cmdLogPath:         logPath + ".cmdlog",
		serialOutputPath:   logPath + ".serial",
		resultsName:        fmt.Sprintf("%s-%s-%s", server.LTMUserName, sharder.testID, shardID),
		unpackedResultsDir: fmt.Sprintf("%sresults-%s-%s-%s", sharder.logDir, server.LTMUserName, sharder.testID, shardID),
	}

	shard.log.WithFields(logrus.Fields{
		"zone":        zone,
		"config":      config,
		"machineType": req.MachineType,
		"cpus":        req.CPUs,
		"memMB":       req.MemoryMB,
		"ssdGB":       req.SSDGB,
		"localSSDGB":  req.LocalSSDGB,
	}).Info("Initializing test shard")

	shard.args = []string{
		"gce-xfstests",
		"--instance-name", shard.name,
		"--gce-zone", shard.zone,
		"--gs-bucket", sharder.gsBucket,
		"--kernel", sharder.gsKernel,
		"--bucket-subdir", sharder.bucketSubdir,
		"--no-email",
		"-c", config,
	}

	if sharder.arch != "" {
		shard.args = append(shard.args, "--arch", sharder.arch)
	}

	if sharder.kernelArch != "" {
		shard.args = append(shard.args, "--kernel-arch", sharder.kernelArch)
	}

	if !check.ContainsStr(sharder.validArgs, "--image-project") && len(sharder.imgProjID) > 0 {
		shard.args = append(shard.args, "--image-project", sharder.imgProjID)
	}

	// outside of ltm -> default is vms timeout
	// inside ltm -> default is no timeout (since ltm monitors vms and forces
	//               reboot and test skip if a test is crashed or stuck)
	// users can override default ltm no timeout by passing --vm-timeout flag
	// below sets no-vm-timeout by default if we do not explictly set anything
	if !check.ContainsStr(sharder.validArgs, "--vm-timeout") &&
			!check.ContainsStr(sharder.validArgs, "--no-vm-timeout"){
		shard.args = append(shard.args, "--no-vm-timeout")
	}

	if sharder.testListPath != "" {
		shard.args = append(shard.args, "--test-list", sharder.testListPath)
	}

	shard.args = append(shard.args, sharder.validArgs...)

	return &shard
}

func (shard *ShardWorker) setStatus(status string) {
	shard.mu.Lock()
	shard.vmStatus = status
	shard.mu.Unlock()
}

func (shard *ShardWorker) getStatus() string {
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	return shard.vmStatus
}

func (shard *ShardWorker) setStart(t time.Time) {
	shard.mu.Lock()
	shard.vmtestStart = t
	shard.mu.Unlock()
}

func (shard *ShardWorker) getStart() time.Time {
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	return shard.vmtestStart
}

func (shard *ShardWorker) getResult() server.ResultType {
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	return shard.testResult
}

func (shard *ShardWorker) setStatusAndResult(status string, res server.ResultType) {
	shard.mu.Lock()
	shard.vmStatus = status
	shard.testResult = res
	shard.mu.Unlock()
}

func (shard *ShardWorker) markDone() {
	shard.mu.Lock()
	shard.done = true
	shard.maxPercent = 100
	shard.mu.Unlock()
}

func (shard *ShardWorker) markVMMaterialized() {
	if shard != nil && shard.quotaLedger != nil && shard.reservationID != 0 {
		shard.quotaLedger.MarkVMMaterialized(shard.reservationID)
	}
}

func (shard *ShardWorker) markDiskMaterialized() {
	if shard != nil && shard.quotaLedger != nil && shard.reservationID != 0 {
		shard.quotaLedger.MarkDiskMaterialized(shard.reservationID)
	}
}

func (shard *ShardWorker) releaseQuota() {
	if shard != nil && shard.quotaLedger != nil && shard.reservationID != 0 {
		shard.quotaLedger.Release(shard.reservationID)
	}
}

func (shard *ShardWorker) isAborted() bool {
	if ltmLifecycle.IsAborting() {
		return true
	}
	return shard.sharder != nil && shard.sharder.isAborted()
}

func (shard *ShardWorker) abortDeleteVM() {
	shard.abortDeleteOnce.Do(func() {
		gce := shard.gceClient()
		if gce == nil || shard.sharder == nil {
			return
		}
		abortDeleteTestVM(gce, shard.sharder.projID, shard.zone, shard.name, shard.log)
	})
}

// Run issues the gce-xfstests command to launch a test VM and monitor its running status.
func (shard *ShardWorker) Run(wg *sync.WaitGroup) {
	defer wg.Done()
	defer shard.releaseQuota()
	defer shard.markDone()
	defer shard.exit()

	if shard.isAborted() {
		shard.setStatusAndResult("aborted by LTM shutdown", server.Error)
		return
	}

	shard.log.WithField("shardInfo", shard.Info()).Debug("Starting shard")
	shard.setStatus("launching")

	file, err := os.Create(shard.cmdLogPath)
	check.Panic(err, shard.log, "Failed to create file")

	cmd := exec.Command(shard.args[0], shard.args[1:]...)
	shard.log.WithField("cmd", cmd.String()).Info("Launching test VM")
	err = check.LimitedRunContext(ltmLifecycle.AbortContext(), cmd, execWorkDir, check.EmptyEnv, file, file)
	file.Close()

	if shard.isAborted() {
		if !errors.Is(err, context.Canceled) {
			// Launch command already started; delete the VM if it was created.
			shard.abortDeleteVM()
		}
		shard.setStatusAndResult("aborted by LTM shutdown", server.Error)
		shard.log.Info("Shard aborted during launch")
		return
	}

	if err != nil {
		shard.releaseQuota()
		shard.log.WithError(err).WithField("cmd", cmd.String()).Error("Failed to start test VM")
		shard.mu.Lock()
		shard.vmStatus = "failed to launch"
		shard.testResult = server.Error
		shard.missingConfigs = assignedConfigs(shard.config)
		shard.resultsInspected = true
		shard.mu.Unlock()
	} else {
		shard.markVMMaterialized()
		shard.monitor()
		if shard.isAborted() {
			shard.abortDeleteVM()
			shard.setStatusAndResult("aborted by LTM shutdown", server.Error)
			shard.log.Info("Shard aborted; skipping result collection")
			return
		}
		shard.finish()
	}
	shard.log.Info("Existing shard process")
}

func (shard *ShardWorker) gceClient() shardGCEClient {
	if shard.gceOverride != nil {
		return shard.gceOverride
	}
	if shard.sharder != nil {
		return shard.sharder.gce
	}
	return nil
}

func (shard *ShardWorker) recordEvent(when time.Time, summary string) {
	shard.mu.Lock()
	if len(shard.eventHistory) < maxShardEventRecords {
		shard.eventHistory = append(shard.eventHistory, shardEventRecord{
			When:    when.UTC(),
			Summary: summary,
		})
	}
	shard.mu.Unlock()
}

func (shard *ShardWorker) refreshTimeout() (time.Duration, string) {
	shard.mu.RLock()
	cfg := shard.currentConfig
	testName := shard.currentTest
	flavorObserved := shard.flavorObserved
	flavor := shard.kernelFlavor
	shard.mu.RUnlock()

	if !flavorObserved && shard.sharder != nil {
		flavor = shard.sharder.getInferredFlavor()
	}

	var store *TestTimeStore
	var ctx ShardTimeoutContext
	if shard.sharder != nil {
		store = shard.sharder.testTimes
		ctx = shard.sharder.timeoutContext()
	} else {
		ctx = ShardTimeoutContext{MonitorTimeout: defaultMonitorTimeout}
	}

	timeout, src := ComputeTestTimeout(store, ctx, cfg, flavor, testName)

	shard.mu.Lock()
	shard.currentTimeout = timeout
	shard.currentTimeoutSrc = src
	shard.mu.Unlock()

	return timeout, src
}

func (shard *ShardWorker) effectiveStallGate() time.Duration {
	if shard.sharder != nil {
		return shard.sharder.effectiveStallGate()
	}
	return defaultStallGate
}

func (shard *ShardWorker) effectivePanicGrace() time.Duration {
	grace := defaultPanicRebootGrace
	if shard.sharder != nil {
		if mt := shard.sharder.timeoutContext().MonitorTimeout; mt > 0 && mt < grace {
			grace = mt
		}
	}
	return grace
}

/*
monitor blocks until the test VM finishes or times out.

It queries the GCE API periodically, streams and parses the serial console
output for progress events and kernel anomalies, and enforces per-test timeouts
and --stall-gate reset policies.
*/
func (shard *ShardWorker) monitor() {
	shard.log.Info("Waiting for test VM to finish")

	monitorStart := time.Now()
	shard.setStart(monitorStart)
	state := &monitorState{
		monitorStart: monitorStart,
	}

	abortCh := ltmLifecycle.AbortContext().Done()

	// Stagger concurrent shards across one monitorInterval so GCE read API
	// calls do not synchronize into periodic bursts.
	if jitter := time.Duration(rand.Int63n(int64(monitorInterval))); jitter > 0 {
		jTimer := time.NewTimer(jitter)
		select {
		case <-abortCh:
			jTimer.Stop()
			shard.abortDeleteVM()
			return
		case <-jTimer.C:
		}
	}

	if shard.isAborted() {
		shard.abortDeleteVM()
		return
	}
	if shard.monitorStep(state, time.Now()) {
		return
	}

	ticker := time.NewTicker(monitorInterval)
	defer ticker.Stop()

	for {
		select {
		case <-abortCh:
			shard.abortDeleteVM()
			return
		case now := <-ticker.C:
			if shard.isAborted() {
				shard.abortDeleteVM()
				return
			}
			if shard.monitorStep(state, now) {
				return
			}
		}
	}
}

// monitorStep executes a single monitoring poll cycle at wall-clock time now.
// It returns true when monitoring should terminate.
func (shard *ShardWorker) monitorStep(state *monitorState, now time.Time) bool {
	baseLog := shard.log
	if baseLog == nil {
		baseLog = logrus.NewEntry(logrus.New())
	}
	log := baseLog.WithField("time", now.Sub(state.monitorStart).Round(time.Second))
	gce := shard.gceClient()
	instanceInfo, err := gce.GetInstanceInfo(shard.sharder.projID, shard.zone, shard.name)

	if err != nil {
		if gcp.NotFound(err) {
			shard.mu.Lock()
			reason := shard.shutdownReason
			seenRunning := shard.seenRunning
			start := shard.vmtestStart
			if reason != "" {
				log.WithField("shutdownReason", reason).Info("Test VM deleted with shutdown_reason")
			} else if start.Equal(state.monitorStart) {
				if !seenRunning {
					shard.vmStatus = "failed to launch"
					log.Error("Test VM failed to launch")
				} else {
					shard.vmStatus = "terminated before starting tests"
					log.Error("Test VM terminated before reporting test status")
				}
			} else {
				log.Info("Test VM no longer exists")
			}
			shard.mu.Unlock()
		} else {
			shard.setStatus("unexpected error")
			log.WithError(err).Panic("Failed to get shard instance info")
		}
		return true
	}

	shard.markVMMaterialized()
	if hasAttachedScratchDisk(instanceInfo) {
		shard.markDiskMaterialized()
	}

	if instanceInfo.Status == "TERMINATED" {
		if !shard.vmTerminated {
			// Drain any final serial console output logged right before preemption/stop.
			_ = shard.pollSerialConsole(state, log)
			shard.setStatus("terminated")
			shard.vmTerminated = true
			shard.vmTermTime = now
			shard.vmTermInterval = restartIntervalMin
			state.offset = 0
			state.scanner.ResetPartial()
			state.activeAnomaly = nil
			state.immediateResetPending = false
			state.immediateResetReason = ""
			state.immediateResetConfig = ""
			state.immediateResetTest = ""
			state.immediateResetProgress = ""
			state.countedCurrentTestIncident = false
			disarmPostIncidentResume(state)
			shard.recordEvent(now, "VM terminated; waiting to restart")
			log.Debug("VM Terminated")
			return false
		}
		if now.Sub(shard.vmTermTime) >= shard.vmTermInterval {
			shard.vmTermInterval *= 2
			if shard.vmTermInterval > restartIntervalMax {
				shard.vmTermInterval = restartIntervalMax
			}
			log.Debug("Restarting VM")
			err := gce.StartVM(shard.sharder.projID, shard.zone, shard.name)
			check.NoError(err, log, "Failed to restart VM")
			shard.vmTermTime = now
		} else {
			log.WithFields(logrus.Fields{
				"interval": shard.vmTermInterval,
			}).Debug("Not yet time to restart")
		}
		return false
	}

	if instanceInfo.Status != "RUNNING" {
		log.WithFields(logrus.Fields{
			"instanceStatus": instanceInfo.Status,
		}).Debug("Unexpected VM instance status")
		return false
	}

	timeoutDirty := false
	wasTerminated := shard.vmTerminated
	shard.vmTerminated = false
	shard.mu.Lock()
	shard.seenRunning = true
	if wasTerminated {
		shard.vmtestStart = now
		shard.vmReset = false
		shard.currentTest = ""
		shard.currentProgress = ""
		timeoutDirty = true
	}
	shard.mu.Unlock()

	metaAdvanced, metaTestStarted, metaFlavorChanged := shard.applyInstanceMetadataAt(instanceInfo.Metadata, now, log)
	if metaAdvanced {
		timeoutDirty = true
		if state.activeAnomaly != nil {
			log.WithField("anomaly", state.activeAnomaly.kind).Info("VM resumed progress via metadata; disarming pending anomaly")
			state.activeAnomaly = nil
		}
		if metaTestStarted {
			onTestStarted(state)
		}
	}
	if metaFlavorChanged {
		timeoutDirty = true
	}

	events := shard.pollSerialConsole(state, log)
	serialDirty, abortStatus, abortReason, abortDetail, abortResult := shard.applySerialEvents(state, events, now, log)
	if serialDirty {
		timeoutDirty = true
	}
	if abortResult != server.DefaultResult {
		eventMsg := abortDetail
		if eventMsg == "" {
			eventMsg = abortStatus
		}
		log.Error(eventMsg)
		shard.recordEvent(now, eventMsg)
		shard.shutdownVM(instanceInfo.Metadata, abortReason)
		shard.setStatusAndResult(abortStatus, abortResult)
		return true
	}

	shard.mu.RLock()
	curTimeout := shard.currentTimeout
	testsStarted := shard.testsStarted
	shard.mu.RUnlock()
	if testsStarted {
		shard.markDiskMaterialized()
	}
	if timeoutDirty || curTimeout == 0 {
		shard.refreshTimeout()
	}

	shard.mu.RLock()
	curStatus := shard.vmStatus
	curStart := shard.vmtestStart
	curReset := shard.vmReset
	curCfg := shard.currentConfig
	curTest := shard.currentTest
	curProg := shard.currentProgress
	effTimeout := shard.currentTimeout
	effTimeoutSrc := shard.currentTimeoutSrc
	shard.mu.RUnlock()

	if curStatus == "launching" {
		if now.Sub(state.monitorStart) > noStatusTimeout {
			shard.shutdownVM(instanceInfo.Metadata, "LTM detected test timeout")
			shard.setStatusAndResult("timeout without launching tests", server.Error)
			log.Errorf("Tests might fail to start, cannot find test status for %s", noStatusTimeout.Round(time.Second))
			return true
		}
		log.Debug("waiting to get test status metadata")
		return false
	}

	if curReset {
		if now.Sub(curStart) > resetTimeout {
			log.Errorf("VM did not come back online after reset, shutting down")
			shard.recordEvent(now, fmt.Sprintf("VM did not come back online within %s after reset", resetTimeout))
			shard.handleResetTimeout(instanceInfo.Metadata)
			return true
		}
		log.WithFields(logrus.Fields{
			"status": curStatus,
			"start":  curStart.Format(time.Stamp),
		}).Debug("Waiting for VM to recover after reset")
		return false
	}

	// 1. PanicPending: allow kernel.panic=60 to flush stack trace and self-reboot
	// cleanly up to panicRebootGrace; never double-reset during the grace window.
	if state.activeAnomaly != nil && state.activeAnomaly.kind == AnomalyPanic {
		panicGrace := shard.effectivePanicGrace()
		elapsed := now.Sub(state.activeAnomaly.firstSeen)
		if elapsed >= panicGrace {
			reason := fmt.Sprintf("kernel panic did not self-reboot within %s (%s)",
				panicGrace.Round(time.Second),
				formatAnomalySummary(AnomalyPanic, state.activeAnomaly.config, state.activeAnomaly.testName))
			return shard.triggerReset(state, instanceInfo.Metadata, now, reason,
				state.activeAnomaly.config, state.activeAnomaly.testName, curProg, log)
		}
		log.WithFields(logrus.Fields{
			"status":     curStatus,
			"panicAge":   elapsed.Round(time.Second),
			"panicGrace": panicGrace.Round(time.Second),
		}).Debug("Waiting for kernel panic self-reboot")
		return false
	}

	// 2. --stall-gate 0 immediate reboot on qualifying non-panic anomaly.
	if state.immediateResetPending {
		reason := state.immediateResetReason
		if reason == "" {
			reason = "kernel anomaly with --stall-gate 0"
		}
		return shard.triggerReset(state, instanceInfo.Metadata, now, reason,
			state.immediateResetConfig, state.immediateResetTest, state.immediateResetProgress, log)
	}

	// 3. --stall-gate > 0: reset if stalled past stallGate after a non-panic anomaly.
	stallGate := shard.effectiveStallGate()
	if state.activeAnomaly != nil && stallGate > 0 {
		elapsed := now.Sub(state.activeAnomaly.firstSeen)
		if elapsed >= stallGate {
			reason := fmt.Sprintf("stalled for %s after %s (stall-gate=%s)",
				elapsed.Round(time.Second),
				formatAnomalySummary(state.activeAnomaly.kind, state.activeAnomaly.config, state.activeAnomaly.testName),
				stallGate.Round(time.Second))
			return shard.triggerReset(state, instanceInfo.Metadata, now, reason,
				state.activeAnomaly.config, state.activeAnomaly.testName, curProg, log)
		}
	}

	// 4. Normal per-test / phase timeout (stall-gate never extends this deadline).
	if now.Sub(curStart) > effTimeout {
		target := curStatus
		if curCfg != "" && curTest != "" {
			target = curCfg + " " + curTest
		} else if curTest != "" {
			target = curTest
		}
		reason := fmt.Sprintf("timeout after %s (limit %s, %s) on %s",
			now.Sub(curStart).Round(time.Second), effTimeout.Round(time.Second), effTimeoutSrc, target)
		return shard.triggerReset(state, instanceInfo.Metadata, now, reason, curCfg, curTest, curProg, log)
	}

	log.WithFields(logrus.Fields{
		"status":  curStatus,
		"start":   curStart.Format(time.Stamp),
		"timeout": effTimeout.Round(time.Second),
		"source":  effTimeoutSrc,
	}).Debug("Keep waiting")
	return false
}

func onTestStarted(state *monitorState) {
	state.panicsWithoutTest = 0
	state.resetsWithoutTest = 0
	state.countedCurrentTestIncident = false
}

func stuckTestKey(cfg, testName, progress string) string {
	if testName == "" {
		return ""
	}
	return cfg + "|" + testName + "|" + progress
}

func recordTestIncident(state *monitorState, cfg, testName, progress string) int {
	key := stuckTestKey(cfg, testName, progress)
	if key == "" {
		return 0
	}
	if state.testIncidentCounts == nil {
		state.testIncidentCounts = make(map[string]int)
	}
	if !state.countedCurrentTestIncident {
		state.countedCurrentTestIncident = true
		state.testIncidentCounts[key]++
	}
	return state.testIncidentCounts[key]
}

func parseProgressPercent(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if !strings.HasSuffix(raw, "%") {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSuffix(raw, "%"))
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func disarmPostIncidentResume(state *monitorState) {
	state.postIncidentResumeActive = false
	state.postIncidentConfig = ""
	state.postIncidentProgress = 0
	state.postIncidentHasProgress = false
	state.resumeLoopReplayed = nil
}

func resetSeenTestsForConfig(state *monitorState, cfg string) {
	state.seenTestsConfig = cfg
	state.seenTestsInConfig = nil
	disarmPostIncidentResume(state)
}

func armPostIncidentResume(state *monitorState, cfg, progress string) {
	if cfg == "" || cfg != state.seenTestsConfig || len(state.seenTestsInConfig) == 0 {
		return
	}
	pct, hasPct := parseProgressPercent(progress)
	state.postIncidentResumeActive = true
	state.postIncidentConfig = cfg
	state.postIncidentProgress = pct
	state.postIncidentHasProgress = hasPct
	state.resumeLoopReplayed = nil
}

func isRepeatBoundaryStatus(display string) bool {
	return strings.HasSuffix(display, " post-test cleanup") ||
		display == "post-test cleanup" ||
		strings.HasSuffix(display, " tests complete") ||
		display == "tests complete" ||
		strings.HasSuffix(display, " already run") ||
		display == "already run"
}

func recordSeenTestAndCheckResumeLoop(state *monitorState, cfg, testName, progress string) (bool, string) {
	if cfg == "" || testName == "" {
		return false, ""
	}
	if state.seenTestsConfig != cfg {
		resetSeenTestsForConfig(state, cfg)
	}
	if state.seenTestsInConfig == nil {
		state.seenTestsInConfig = make(map[string]bool)
	}

	alreadySeen := state.seenTestsInConfig[testName]
	state.seenTestsInConfig[testName] = true

	if !state.postIncidentResumeActive || state.postIncidentConfig != cfg {
		return false, ""
	}

	curPct, curHasPct := parseProgressPercent(progress)
	if !alreadySeen || (state.postIncidentHasProgress && curHasPct && curPct > state.postIncidentProgress) {
		disarmPostIncidentResume(state)
		return false, ""
	}

	if state.resumeLoopReplayed == nil {
		state.resumeLoopReplayed = make(map[string]bool)
	}
	state.resumeLoopReplayed[testName] = true
	if len(state.resumeLoopReplayed) >= maxResumeLoopReplayedTests {
		progSuffix := ""
		if progress != "" {
			progSuffix = " at " + progress
		}
		return true, fmt.Sprintf("resume loop: VM re-ran %d already-completed tests in %s%s after reset/panic (latest: %s)",
			len(state.resumeLoopReplayed), cfg, progSuffix, testName)
	}
	return false, ""
}

func formatAnomalySummary(kind AnomalyKind, cfg, testName string) string {
	switch {
	case cfg != "" && testName != "":
		return fmt.Sprintf("%s on %s %s", kind, cfg, testName)
	case testName != "":
		return fmt.Sprintf("%s on %s", kind, testName)
	case cfg != "":
		return fmt.Sprintf("%s on %s", kind, cfg)
	default:
		return string(kind)
	}
}

func (shard *ShardWorker) triggerReset(state *monitorState, metadata *compute.Metadata, now time.Time, reason string, incCfg, incTest, incProg string, log *logrus.Entry) bool {
	state.resetsWithoutTest++
	stuckCount := recordTestIncident(state, incCfg, incTest, incProg)

	if state.resetsWithoutTest >= maxConsecutiveResetsWithoutTest {
		msg := fmt.Sprintf("boot loop: %d consecutive resets without test progress (%s)", state.resetsWithoutTest, reason)
		log.Error(msg)
		shard.recordEvent(now, msg)
		shard.shutdownVM(metadata, "LTM detected VM boot/hang loop")
		shard.setStatusAndResult("hung in boot loop", server.Hang)
		return true
	}
	if stuckCount >= maxSameTestStuckIncidents {
		target := strings.TrimSpace(incCfg + " " + incTest)
		msg := fmt.Sprintf("stuck loop: %d repeated incidents on %s (%s)", stuckCount, target, reason)
		log.Error(msg)
		shard.recordEvent(now, msg)
		shard.shutdownVM(metadata, "LTM detected repeated hang on same test")
		shard.setStatusAndResult("stuck loop on "+target, server.Hang)
		return true
	}

	log.WithField("reason", reason).Info("Resetting VM")
	shard.recordEvent(now, "ResetVM: "+reason)
	err := shard.gceClient().ResetVM(shard.sharder.projID, shard.zone, shard.name)
	if err != nil {
		log.WithError(err).Errorf("Failed to reset %s", shard.name)
		shard.setStatusAndResult("failed to reset after timeout", server.Error)
		return true
	}

	state.activeAnomaly = nil
	state.immediateResetPending = false
	state.immediateResetReason = ""
	state.immediateResetConfig = ""
	state.immediateResetTest = ""
	state.immediateResetProgress = ""
	armPostIncidentResume(state, incCfg, incProg)

	shard.mu.Lock()
	shard.vmReset = true
	shard.vmtestStart = now
	shard.mu.Unlock()
	return false
}

func (shard *ShardWorker) appendSerialChunk(offset int64, output *compute.SerialPortOutput, gap bool, log *logrus.Entry) error {
	file, err := os.OpenFile(shard.serialOutputPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if !check.NoError(err, log, "Failed to open file") {
		return err
	}
	defer file.Close()

	if gap {
		log.WithField("newStart", output.Start).Info("Missing some serial port output")
		_, err := file.WriteString(fmt.Sprintf(
			"\n!=====Missing data from %d to %d=====!\n", offset, output.Start))
		if !check.NoError(err, log, "Failed to write file") {
			return err
		}
	}
	if len(output.Contents) > 0 {
		log.Debug("Writing serial port output to file")
		_, err = file.WriteString(output.Contents)
		if !check.NoError(err, log, "Failed to write file") {
			return err
		}
	}
	return nil
}

// pollSerialConsole fetches up to maxSerialChunksPerTick chunks of serial port
// output, appends raw bytes to serialOutputPath, and parses chronological events.
func (shard *ShardWorker) pollSerialConsole(state *monitorState, log *logrus.Entry) []SerialEvent {
	var allEvents []SerialEvent
	gce := shard.gceClient()

	for chunkIdx := 0; chunkIdx < maxSerialChunksPerTick; chunkIdx++ {
		chunkLog := log.WithField("offset", state.offset)
		output, err := gce.GetSerialPortOutput(
			shard.sharder.projID, shard.zone, shard.name, state.offset)
		if err != nil {
			chunkLog.Debug("Unable to get serial output, VM might be down")
			break
		}
		if output == nil {
			break
		}

		gap := output.Start > state.offset
		bufferReset := output.Start < state.offset || output.Next < state.offset
		if gap || bufferReset {
			state.scanner.ResetPartial()
		}

		if shard.serialOutputPath != "" && (gap || len(output.Contents) > 0) {
			if err := shard.appendSerialChunk(state.offset, output, gap, chunkLog); err != nil {
				break
			}
		}

		if len(output.Contents) > 0 {
			if evs := state.scanner.Feed(output.Contents); len(evs) > 0 {
				allEvents = append(allEvents, evs...)
			}
		}

		prevOffset := state.offset
		state.offset = output.Next

		if len(output.Contents) < serialDrainChunkThreshold || output.Next <= prevOffset {
			break
		}
	}

	return allEvents
}

func parseKmsgHHMM(display string, fallback time.Time) string {
	fields := strings.Fields(display)
	if len(fields) == 2 && len(fields[1]) >= 5 {
		return fields[1][:5]
	}
	return fallback.UTC().Format("15:04")
}

func (shard *ShardWorker) applySerialEvents(state *monitorState, events []SerialEvent, now time.Time, log *logrus.Entry) (timeoutDirty bool, abortStatus string, abortReason string, abortDetail string, abortResult server.ResultType) {
	stallGate := shard.effectiveStallGate()

	for _, ev := range events {
		switch ev.Kind {
		case SerialEventStatus:
			shard.mu.Lock()
			shard.serialEventsSeen = true
			shard.lastKmsgTest = ""
			shard.vmStatus = ev.Display
			shard.vmtestStart = now
			shard.vmReset = false
			shard.currentConfig = ev.Config
			shard.currentTest = ""
			shard.currentProgress = ""
			if ev.HasFlavor {
				shard.kernelFlavor = ev.Flavor
				shard.flavorObserved = true
			}
			if isTestRunningStatus(ev.Display) {
				shard.testsStarted = true
			}
			if p := shardPercent(shard.config, ev.Display, shard.done); p > shard.maxPercent {
				shard.maxPercent = p
			}
			shard.mu.Unlock()

			timeoutDirty = true
			if isRepeatBoundaryStatus(ev.Display) {
				resetSeenTestsForConfig(state, ev.Config)
			} else if ev.Config != "" && state.seenTestsConfig != "" && ev.Config != state.seenTestsConfig {
				resetSeenTestsForConfig(state, ev.Config)
			}
			if state.activeAnomaly != nil {
				log.WithFields(logrus.Fields{
					"anomaly": state.activeAnomaly.kind,
					"status":  ev.Display,
				}).Info("VM resumed progress on serial console; disarming pending anomaly")
				state.activeAnomaly = nil
			}

		case SerialEventTestStart:
			shard.mu.Lock()
			shard.serialEventsSeen = true
			shard.lastKmsgTest = ""
			shard.vmStatus = ev.Display
			shard.vmtestStart = now
			shard.vmReset = false
			shard.testsStarted = true
			shard.currentConfig = ev.Config
			shard.currentTest = ev.TestName
			shard.currentProgress = ev.Progress
			if ev.HasFlavor {
				shard.kernelFlavor = ev.Flavor
				shard.flavorObserved = true
			}
			if p := shardPercent(shard.config, ev.Display, shard.done); p > shard.maxPercent {
				shard.maxPercent = p
			}
			shard.mu.Unlock()

			timeoutDirty = true
			onTestStarted(state)
			if state.activeAnomaly != nil {
				log.WithFields(logrus.Fields{
					"anomaly": state.activeAnomaly.kind,
					"test":    ev.TestName,
				}).Info("New test started on serial console; disarming pending anomaly")
				state.activeAnomaly = nil
			}
			if tripped, detail := recordSeenTestAndCheckResumeLoop(state, ev.Config, ev.TestName, ev.Progress); tripped {
				return timeoutDirty,
					"resume loop on " + ev.Config,
					"LTM detected VM resume loop re-running completed tests",
					detail,
					server.Hang
			}

		case SerialEventWarn:
			log.WithFields(logrus.Fields{
				"cfg":    ev.Config,
				"test":   ev.TestName,
				"reason": ev.Reason,
				"msg":    ev.Display,
			}).Warn("Observed TEST_DIR warning on serial console")
			shard.mu.Lock()
			shard.sawTestDirWarning = true
			if len(shard.testDirWarnings) < 16 {
				shard.testDirWarnings = append(shard.testDirWarnings, ev.Display)
			}
			shard.mu.Unlock()
			shard.recordEvent(now, "TEST_DIR warning: "+ev.Display)

		case SerialEventKmsgTestStart:
			shard.mu.Lock()
			if shard.serialEventsSeen {
				shard.mu.Unlock()
				continue
			}
			cfg := shard.currentConfig
			if cfg == "" {
				if assigned := assignedConfigs(shard.config); len(assigned) == 1 {
					cfg = assigned[0]
					shard.currentConfig = cfg
				}
			}
			prog := shard.currentProgress
			if prog == "" {
				prog = "--%"
			}
			hhmm := parseKmsgHHMM(ev.Display, now)
			if cfg != "" {
				shard.vmStatus = fmt.Sprintf("%s %s %s %s", hhmm, cfg, prog, ev.TestName)
			} else {
				shard.vmStatus = fmt.Sprintf("%s %s", hhmm, ev.TestName)
			}
			shard.vmtestStart = now
			shard.vmReset = false
			shard.testsStarted = true
			shard.currentTest = ev.TestName
			shard.lastKmsgTest = ev.TestName
			if p := shardPercent(shard.config, shard.vmStatus, shard.done); p > shard.maxPercent {
				shard.maxPercent = p
			}
			shard.mu.Unlock()

			timeoutDirty = true
			onTestStarted(state)
			if state.activeAnomaly != nil {
				log.WithFields(logrus.Fields{
					"anomaly": state.activeAnomaly.kind,
					"test":    ev.TestName,
				}).Info("New test started via kmsg; disarming pending anomaly")
				state.activeAnomaly = nil
			}

		case SerialEventBootBanner:
			state.bootCount++
			if state.activeAnomaly != nil && state.activeAnomaly.kind == AnomalyPanic {
				state.activeAnomaly.sawBootBanner = true
			}
			log.WithFields(logrus.Fields{
				"bootCount": state.bootCount,
				"banner":    ev.RawLine,
			}).Info("Observed kernel boot banner on serial console")

		case SerialEventAnomaly:
			shard.mu.RLock()
			curCfg := shard.currentConfig
			curTest := shard.currentTest
			curProg := shard.currentProgress
			shard.mu.RUnlock()

			summary := formatAnomalySummary(ev.Anomaly, curCfg, curTest)
			shard.mu.Lock()
			shard.sawKernelAnomaly = true
			shard.lastAnomalySummary = summary
			shard.mu.Unlock()

			if ev.Anomaly == AnomalyPanic {
				// Kernel is already panicking and self-rebooting via kernel.panic=60;
				// clear any pending immediate reset from a preceding Oops in the same chunk.
				state.immediateResetPending = false
				state.immediateResetReason = ""
				state.immediateResetConfig = ""
				state.immediateResetTest = ""
				state.immediateResetProgress = ""

				isNewPanic := state.activeAnomaly == nil ||
					state.activeAnomaly.kind != AnomalyPanic ||
					state.activeAnomaly.sawBootBanner
				if isNewPanic {
					state.activeAnomaly = &activeAnomalyState{
						kind:      AnomalyPanic,
						firstSeen: now,
						rawLine:   ev.RawLine,
						config:    curCfg,
						testName:  curTest,
					}
					state.panicsWithoutTest++
					stuckCount := recordTestIncident(state, curCfg, curTest, curProg)

					log.WithFields(logrus.Fields{
						"anomaly": summary,
						"line":    ev.RawLine,
					}).Warn("Detected kernel panic on serial console")
					shard.recordEvent(now, fmt.Sprintf("Detected %s: %s", summary, ev.RawLine))

					if state.panicsWithoutTest >= maxConsecutivePanicsWithoutTest {
						return timeoutDirty,
							"kernel panic boot loop",
							"LTM detected kernel panic boot loop",
							"",
							server.Crash
					}
					if stuckCount >= maxSameTestStuckIncidents {
						target := strings.TrimSpace(curCfg + " " + curTest)
						return timeoutDirty,
							"stuck panic loop on " + target,
							"LTM detected repeated panic on same test",
							"",
							server.Hang
					}
					armPostIncidentResume(state, curCfg, curProg)
				}
				continue
			}

			// Non-panic anomaly (hung_task, soft_lockup, hard_lockup, rcu_stall,
			// workqueue_lockup, oops).
			if state.activeAnomaly != nil && state.activeAnomaly.kind == AnomalyPanic {
				// Already handling a kernel panic; keep PanicPending intact.
				continue
			}

			if stallGate == 0 {
				if !state.immediateResetPending {
					state.immediateResetPending = true
					state.immediateResetReason = fmt.Sprintf("kernel %s (stall-gate=0)", summary)
					state.immediateResetConfig = curCfg
					state.immediateResetTest = curTest
					state.immediateResetProgress = curProg
					log.WithFields(logrus.Fields{
						"anomaly": summary,
						"line":    ev.RawLine,
					}).Warn("Detected kernel anomaly with --stall-gate 0; scheduling immediate reset")
					shard.recordEvent(now, fmt.Sprintf("Detected %s (stall-gate=0): %s", summary, ev.RawLine))
				}
				continue
			}

			if state.activeAnomaly == nil {
				state.activeAnomaly = &activeAnomalyState{
					kind:      ev.Anomaly,
					firstSeen: now,
					rawLine:   ev.RawLine,
					config:    curCfg,
					testName:  curTest,
				}
				log.WithFields(logrus.Fields{
					"anomaly":   summary,
					"stallGate": stallGate.Round(time.Second),
					"line":      ev.RawLine,
				}).Warn("Detected kernel anomaly on serial console; arming stall-gate")
				shard.recordEvent(now, fmt.Sprintf("Detected %s (stall-gate=%s): %s", summary, stallGate.Round(time.Second), ev.RawLine))
			}
			// Repeated splats while activeAnomaly is already armed deliberately do
			// NOT extend firstSeen.
		}
	}

	return timeoutDirty, "", "", "", server.DefaultResult
}

func parseMetadataKernelVersion(raw string) (string, bool) {
	fields := strings.Fields(raw)
	var ver string
	if len(fields) >= 3 && fields[0] == "Linux" {
		ver = fields[2]
	} else if len(fields) == 1 {
		ver = fields[0]
	} else {
		return "", false
	}
	if err := check.ValidateTestID(ver); err != nil {
		return "", false
	}
	return ver, true
}

func parseMetadataStatus(status string) (cfg string, progress string, testName string) {
	fields := strings.Fields(status)
	if len(fields) >= 2 && strings.Contains(fields[1], "/") {
		cfg = fields[1]
		if len(fields) >= 4 && strings.HasSuffix(fields[2], "%") {
			progress = fields[2]
			testName = fields[3]
		}
	}
	return cfg, progress, testName
}

func (shard *ShardWorker) applyInstanceMetadata(metadata *compute.Metadata, log *logrus.Entry) {
	shard.applyInstanceMetadataAt(metadata, time.Now(), log)
}

func (shard *ShardWorker) applyInstanceMetadataAt(metadata *compute.Metadata, now time.Time, log *logrus.Entry) (statusAdvanced bool, testStarted bool, flavorChanged bool) {
	if metadata == nil {
		return false, false, false
	}
	for _, metaData := range metadata.Items {
		if metaData == nil || metaData.Value == nil {
			continue
		}
		switch metaData.Key {
		case "status":
			val := *metaData.Value
			shard.mu.Lock()
			if val != shard.lastMetaStatus {
				shard.lastMetaStatus = val
				if !shard.serialEventsSeen {
					cfg, prog, testName := parseMetadataStatus(val)
					isLaggingKmsg := testName != "" && testName == shard.lastKmsgTest
					shard.vmStatus = val
					shard.currentConfig = cfg
					shard.currentProgress = prog
					shard.currentTest = testName
					if isTestRunningStatus(val) {
						shard.testsStarted = true
					}
					if p := shardPercent(shard.config, val, shard.done); p > shard.maxPercent {
						shard.maxPercent = p
					}
					if isLaggingKmsg {
						shard.lastKmsgTest = ""
					} else {
						shard.lastKmsgTest = ""
						shard.vmtestStart = now
						shard.vmReset = false
						statusAdvanced = true
						if testName != "" {
							testStarted = true
						}
					}
				}
			}
			shard.mu.Unlock()
		case "shutdown_reason":
			if val := strings.TrimSpace(*metaData.Value); val != "" {
				shard.mu.Lock()
				shard.shutdownReason = val
				shard.mu.Unlock()
			}
		case "kernel_version":
			if ver, ok := parseMetadataKernelVersion(*metaData.Value); ok {
				if shard.sharder != nil && shard.sharder.setKernelVersionIfUnknown(ver) {
					if log != nil {
						log.WithField("kernelVersion", ver).Info("Updated kernel version from shard metadata")
					}
					if inf := InferKernelFlavor(ver, ""); inf != "" {
						prev := shard.sharder.getInferredFlavor()
						shard.sharder.setInferredFlavorIfEmpty(inf)
						if prev == "" {
							flavorChanged = true
						}
					}
				}
			}
		}
	}
	return statusAdvanced, testStarted, flavorChanged
}

func (shard *ShardWorker) shutdownVM(metadata *compute.Metadata, reason string) {
	if shard.sharder != nil && shard.sharder.keepDeadVM {
		return
	}
	if shutdownOnTimeoutOverride != nil {
		shutdownOnTimeoutOverride(shard, metadata, reason)
		return
	}
	shard.shutdownOnTimeout(metadata, reason)
}

func (shard *ShardWorker) handleResetTimeout(metadata *compute.Metadata) {
	shard.shutdownVM(metadata, "LTM detected test hang after reset")
	shard.setStatusAndResult("hung after reset", server.Hang)
}

func (shard *ShardWorker) shutdownOnTimeout(metadata *compute.Metadata, reason string) {
	if reason == "" {
		reason = "LTM detected test timeout"
	}
	log := shard.log
	if log == nil {
		log = logrus.NewEntry(logrus.New())
	}
	log.WithField("reason", reason).Info("Shutting down")
	shard.mu.Lock()
	shard.vmTimeout = true
	shard.mu.Unlock()

	gce := shard.gceClient()
	if metadata != nil {
		hasReason := false
		for _, item := range metadata.Items {
			if item != nil && item.Key == "shutdown_reason" {
				hasReason = true
				break
			}
		}
		if !hasReason {
			val := reason
			metadata.Items = append(metadata.Items, &compute.MetadataItems{
				Key:   "shutdown_reason",
				Value: &val,
			})
			err := gce.SetMetadata(shard.sharder.projID, shard.zone, shard.name, metadata)
			check.NoError(err, log, "Failed to set VM metadata")
			if metadataSettleDelay > 0 {
				// allow some time for metadata to be set
				time.Sleep(metadataSettleDelay)
			}
		}
	}
	err := gce.DeleteInstance(shard.sharder.projID, shard.zone, shard.name)
	check.NoError(err, log, "Failed to delete VM")
}

// handleMissingTarball classifies a shard whose results tarball was never
// uploaded to GCS (for example, a hard hang/crash or a manual abort).
func (shard *ShardWorker) handleMissingTarball() {
	assigned := assignedConfigs(shard.config)
	shard.mu.Lock()
	shard.missingConfigs = assigned
	shard.resultsInspected = true
	if shard.testResult == server.DefaultResult {
		if shard.testsStarted {
			shard.testResult = server.Crash
		} else {
			shard.testResult = server.Error
			if shard.vmStatus == "launching" {
				shard.vmStatus = "finished without launching tests"
			}
		}
	}
	if shard.shutdownReason != "" && !strings.HasPrefix(shard.vmStatus, "aborted (") {
		shard.vmStatus = fmt.Sprintf("aborted (%s) at: %s", shard.shutdownReason, shard.vmStatus)
	}
	shard.mu.Unlock()
}

// evaluateUnpackedResults inspects an unpacked shard result directory, updates
// shard completeness/classification fields, and reports whether the serial log
// must be kept.
func (shard *ShardWorker) evaluateUnpackedResults(resultsDir string, checkReboots bool) bool {
	assigned := assignedConfigs(shard.config)
	inspection := inspectShardResults(resultsDir, assigned)

	hasRebootErrors := false
	if checkReboots {
		cmd := exec.Command(resultsNoRebootsPath, resultsDir)
		if len(resultsNoRebootsEnv) > 0 {
			cmd.Env = os.Environ()
			for k, v := range resultsNoRebootsEnv {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
		err := cmd.Run()
		if err != nil {
			hasRebootErrors = true
			if shard.log != nil {
				check.NoError(err, shard.log, "Failed to check for VM reboots")
			}
		}
	}

	shard.mu.Lock()
	defer shard.mu.Unlock()

	if inspection.shutdownReason != "" && shard.shutdownReason == "" {
		shard.shutdownReason = inspection.shutdownReason
	}
	shard.missingConfigs = inspection.missingConfigs
	shard.incompleteConfigs = inspection.incompleteConfigs
	shard.setupErrors = inspection.setupErrors
	shard.xmlSummary = inspection
	shard.resultsInspected = true

	abortedOrIncomplete := len(inspection.incompleteConfigs) > 0 ||
		inspection.hasTimeoutOrAbort ||
		shard.shutdownReason != ""
	startedTests := shard.testsStarted ||
		inspection.hasRealTests ||
		inspection.hasCompletedMarker ||
		inspection.hasRuntimeError

	if shard.testResult == server.DefaultResult {
		if abortedOrIncomplete {
			if startedTests {
				shard.testResult = server.Crash
			} else {
				shard.testResult = server.Error
			}
		} else if len(inspection.missingConfigs) > 0 || len(inspection.setupErrors) > 0 || inspection.xmlParseErrors > 0 {
			shard.testResult = server.Error
		}
	}

	if shard.testResult == server.DefaultResult {
		shard.vmStatus = "finished"
	} else if shard.shutdownReason != "" && !strings.HasPrefix(shard.vmStatus, "aborted (") && shard.vmStatus != "hung after reset" && shard.vmStatus != "timeout without launching tests" {
		shard.vmStatus = fmt.Sprintf("aborted (%s) at: %s", shard.shutdownReason, shard.vmStatus)
	} else if shard.vmStatus != "hung after reset" && shard.vmStatus != "timeout without launching tests" && shard.vmStatus != "failed to launch" {
		if len(inspection.incompleteConfigs) > 0 {
			shard.vmStatus = fmt.Sprintf("incomplete at: %s", shard.vmStatus)
		} else if len(inspection.missingConfigs) > 0 {
			shard.vmStatus = "finished with missing configs"
		} else if len(inspection.setupErrors) > 0 {
			shard.vmStatus = "finished with setup errors"
		} else if inspection.xmlParseErrors > 0 {
			shard.vmStatus = "finished with broken results.xml"
		}
	}

	keepSerial := hasRebootErrors ||
		shard.vmTimeout ||
		shard.sawKernelAnomaly ||
		shard.sawTestDirWarning ||
		len(inspection.missingConfigs) > 0 ||
		len(inspection.incompleteConfigs) > 0 ||
		len(inspection.setupErrors) > 0 ||
		inspection.xmlParseErrors > 0 ||
		inspection.hasRuntimeError ||
		shard.shutdownReason != "" ||
		shard.testResult != server.DefaultResult
	return keepSerial
}

/*
finish calls gce-xfstests scripts to fetch and unpack test result files.
It deletes the results in gs bucket and determines testResult:

  - Default: VM finishes without issues, all assigned configs completed cleanly;
  - Crash:   VM crashed or was aborted/stopped after tests started;
  - Hang:    VM stayed hung after reset;
  - Error:   VM failed to launch, was aborted before tests started, has missing
    configs or setup errors, or hit another unexpected error.
*/
func (shard *ShardWorker) finish() {
	shard.log.Info("Finishing shard")

	url := shard.getResults()
	if url == "" {
		shard.handleMissingTarball()
		shard.log.Error("Failed to find result file")
		return
	}

	cmd := exec.Command("gce-xfstests", "get-results", "--unpack-dir",
		shard.sharder.logDir, url)
	cmdLog := shard.log.WithField("cmd", cmd.String())
	w := cmdLog.Writer()
	defer w.Close()
	err := check.LimitedRun(cmd, check.RootDir, check.EmptyEnv, w, w)
	check.Panic(err, cmdLog, "Failed to run get-results")

	if !check.DirExists(shard.unpackedResultsDir) {
		shard.log.Panic("Failed to find unpacked result files")
	}

	keepSerial := shard.evaluateUnpackedResults(shard.unpackedResultsDir, true)
	if !keepSerial && check.FileExists(shard.serialOutputPath) {
		err = os.Remove(shard.serialOutputPath)
		check.NoError(err, shard.log, "Failed to remove serial output file")
	}

	gce := shard.gceClient()
	prefix := fmt.Sprintf("%s/results.%s", shard.sharder.bucketSubdir, shard.resultsName)
	_, err = gce.DeleteFiles(prefix)
	check.NoError(err, shard.log, "Failed to delete file")

	prefix = fmt.Sprintf("%s/summary.%s", shard.sharder.bucketSubdir, shard.resultsName)
	_, err = gce.DeleteFiles(prefix)
	check.NoError(err, shard.log, "Failed to delete file")
}

// getResults fetches the test result files.
// It returns empty string if cannot find the result file in maxAttempts.
func (shard *ShardWorker) getResults() string {
	shard.log.Info("Fetching test results")
	gce := shard.gceClient()
	prefix := fmt.Sprintf("%s/results.%s", shard.sharder.bucketSubdir, shard.resultsName)
	for attempts := maxAttempts; attempts > 0; attempts-- {
		resultFiles, err := gce.GetFileNames(prefix)
		check.NoError(err, shard.log, "Failed to get GS filenames")
		resultURL := check.SelectResultTarball(shard.sharder.gsBucket, resultFiles)
		if err == nil && resultURL != "" {
			shard.log.WithField("resultURL", resultURL).Info("Found result file url")
			return resultURL

		}
		shard.log.WithFields(logrus.Fields{
			"attemptsLeft": attempts,
			"prefix":       prefix,
			"resultURL":    resultURL,
			"err":          err,
		}).Debug("No GS file with matching url")
		time.Sleep(gsInterval)
	}
	return ""
}

// Info returns structured shard information.
func (shard *ShardWorker) Info() server.ShardInfo {
	shard.mu.RLock()
	status := shard.vmStatus
	start := shard.vmtestStart
	result := shard.testResult
	done := shard.done
	maxPct := shard.maxPercent
	timeout := shard.currentTimeout
	timeoutSrc := shard.currentTimeoutSrc
	lastAnomaly := shard.lastAnomalySummary
	shard.mu.RUnlock()

	pct := shardPercent(shard.config, status, done)
	if maxPct > pct {
		pct = maxPct
	}

	timeoutStr := ""
	if !done && timeout > 0 {
		if timeoutSrc != "" {
			timeoutStr = fmt.Sprintf("%s (%s)", timeout.Round(time.Second), timeoutSrc)
		} else {
			timeoutStr = timeout.Round(time.Second).String()
		}
	}

	return server.ShardInfo{
		ID:          shard.shardID,
		Config:      shard.config,
		Zone:        shard.zone,
		MachineType: shard.req.MachineType,
		Status:      status,
		State:       shardState(status, done),
		Percent:     pct,
		Time:        time.Since(start).Round(time.Second).String(),
		Timeout:     timeoutStr,
		LastAnomaly: lastAnomaly,
		Result:      result.String(),
	}
}

// exit handles panic from shard run.
func (shard *ShardWorker) exit() {
	if r := recover(); r != nil {
		shard.log.Error("Shard exits with error, get stack trace")
		shard.log.Error(string(debug.Stack()))
		if check.FileExists(shard.serialOutputPath) {
			shard.log.Warn("Serial port output is found")
		} else {
			shard.log.Warn("Serial port output is not found")
		}
		shard.mu.Lock()
		if shard.testResult == server.DefaultResult {
			shard.testResult = server.Error
		}
		shard.mu.Unlock()
	}
}
