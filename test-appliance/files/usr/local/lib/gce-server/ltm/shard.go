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
	"fmt"
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"thunk.org/gce-server/util/check"
	"thunk.org/gce-server/util/gcp"
	"thunk.org/gce-server/util/server"

	"github.com/sirupsen/logrus"
	"google.golang.org/api/compute/v1"
)

// ShardWorker manages a single test VM.
type ShardWorker struct {
	mu        sync.RWMutex
	sharder   *ShardScheduler
	shardID   string
	name      string
	zone      string
	config    string
	req       ResourceReq
	args      []string
	vmTimeout bool

	vmStatus       string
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
}

var (
	resultsNoRebootsPath      = "/usr/local/bin/results_no_reboots"
	resultsNoRebootsEnv       = map[string]string{}
	shutdownOnTimeoutOverride func(shard *ShardWorker, metadata *compute.Metadata, reason string)
)

const (
	noStatusTimeout    = 10 * time.Minute
	monitorInterval    = 60 * time.Second
	restartIntervalMin = 1 * time.Minute
	restartIntervalMax = 60 * time.Minute
	resetTimeout       = 10 * time.Minute
	gsInterval         = 10 * time.Second
	maxAttempts        = 5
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

// Run issues the gce-xfstests command to launch a test VM and monitor its running status.
func (shard *ShardWorker) Run(wg *sync.WaitGroup) {
	defer wg.Done()
	defer shard.markDone()
	defer shard.exit()

	shard.log.WithField("shardInfo", shard.Info()).Debug("Starting shard")
	shard.setStatus("launching")

	file, err := os.Create(shard.cmdLogPath)
	check.Panic(err, shard.log, "Failed to create file")

	cmd := exec.Command(shard.args[0], shard.args[1:]...)
	shard.log.WithField("cmd", cmd.String()).Info("Launching test VM")
	err = check.LimitedRun(cmd, execWorkDir, check.EmptyEnv, file, file)
	file.Close()

	if err != nil {
		shard.log.WithError(err).WithField("cmd", cmd.String()).Error("Failed to start test VM")
		shard.mu.Lock()
		shard.vmStatus = "failed to launch"
		shard.testResult = server.Error
		shard.missingConfigs = assignedConfigs(shard.config)
		shard.resultsInspected = true
		shard.mu.Unlock()
	} else {
		shard.monitor()
		shard.finish()
	}
	shard.log.Info("Existing shard process")
}

/*
monitor blocks until the test VM finishes or timeout.

It queries the GCE api periodically and logs the serial console output
to a local file. If the VM no longer exists, stops running, or the
running test hasn't changed for more than monitorTimeout, the monitor
kills the test vm and returns.
*/
func (shard *ShardWorker) monitor() {
	shard.log.Info("Waiting for test VM to finish")

	var offset int64
	ticker := time.NewTicker(monitorInterval)
	defer ticker.Stop()
	monitorStart := time.Now()
	shard.setStart(monitorStart)

	for range ticker.C {
		log := shard.log.WithField("time", time.Since(monitorStart).Round(time.Second))
		instanceInfo, err := shard.sharder.gce.GetInstanceInfo(shard.sharder.projID, shard.zone, shard.name)

		if err != nil {
			if gcp.NotFound(err) {
				shard.mu.Lock()
				reason := shard.shutdownReason
				seenRunning := shard.seenRunning
				start := shard.vmtestStart
				if reason != "" {
					log.WithField("shutdownReason", reason).Info("Test VM deleted with shutdown_reason")
				} else if start == monitorStart {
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
			return
		}

		if !shard.vmTerminated {
			offset = shard.updateSerialData(offset)
		}

		if instanceInfo.Status == "TERMINATED" {
			if !shard.vmTerminated {
				shard.setStatus("terminated")
				shard.vmTerminated = true
				shard.vmTermTime = time.Now()
				shard.vmTermInterval = restartIntervalMin
				offset = 0
				log.Debug("VM Terminated")
				continue
			} else {
				if time.Since(shard.vmTermTime) >
					shard.vmTermInterval {
					shard.vmTermInterval *= 2
					if shard.vmTermInterval > restartIntervalMax {
						shard.vmTermInterval = restartIntervalMax
					}
					log.Debug("Restarting VM")
					err := shard.sharder.gce.StartVM(shard.sharder.projID, shard.zone, shard.name)
					check.NoError(err, log, "Failed to restart VM")
					shard.vmTermTime = time.Now()
				} else {
					log.WithFields(logrus.Fields{
						"interval": shard.vmTermInterval,
					}).Debug("Not yet time to restart")
				}
			}
		} else if instanceInfo.Status != "RUNNING" {
			log.WithFields(logrus.Fields{
				"instanceStatus": instanceInfo.Status,
			}).Debug("Unexpected VM instance status")
			continue
		} else {
			shard.vmTerminated = false
			shard.mu.Lock()
			shard.seenRunning = true
			shard.mu.Unlock()
		}

		shard.applyInstanceMetadata(instanceInfo.Metadata, log)
		if shard.getStatus() == "launching" {
			if time.Since(monitorStart) > noStatusTimeout {
				if !shard.sharder.keepDeadVM {
					shard.shutdownOnTimeout(instanceInfo.Metadata, "LTM detected test timeout")
				}
				shard.setStatusAndResult("timeout without launching tests", server.Error)

				log.Errorf("Tests might fail to start, cannot find test status for %s", noStatusTimeout.Round(time.Second))
				return
			}
			log.Debug("waiting to get test status metadata")
		}

		if shard.vmReset && time.Since(shard.getStart()) > resetTimeout {
			log.Errorf("VM did not come back online after reset, shutting down")
			shard.handleResetTimeout(instanceInfo.Metadata)
			return
		}

		// Reset VM if we don't get a status update
		// Skip check if we are already performing a reset
		// Selftests may limit monitorTimeout to shorter than noStatusTimeout
		//    so skip check if we are still launching
		if time.Since(shard.getStart()) > shard.sharder.monitorTimeout &&
			!shard.vmReset && shard.getStatus() != "launching" {
			log.Debug("Resetting VM")
			err := shard.sharder.gce.ResetVM(shard.sharder.projID, shard.zone, shard.name)
			if err != nil {
				log.Errorf("Failed to reset %s", shard.name)
				shard.setStatusAndResult("failed to reset after timeout", server.Error)
				return
			}
			shard.vmReset = true
			shard.setStart(time.Now())
		}

		shard.mu.RLock()
		curStatus := shard.vmStatus
		curStart := shard.vmtestStart
		shard.mu.RUnlock()
		log.WithFields(logrus.Fields{
			"status": curStatus,
			"start":  curStart.Format(time.Stamp),
		}).Debug("Keep waiting")
	}
}

// updateSerialData writes the serial port output from the test VM to local log file.
func (shard *ShardWorker) updateSerialData(offset int64) int64 {
	log := shard.log.WithField("offset", offset)
	output, err := shard.sharder.gce.GetSerialPortOutput(
		shard.sharder.projID, shard.zone, shard.name, offset)
	if err != nil {
		log.Debug("Unable to get serial output, VM might be down")
		return offset
	}

	file, err := os.OpenFile(shard.serialOutputPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if !check.NoError(err, log, "Failed to open file") {
		return offset
	}
	defer file.Close()

	if output.Start > offset {
		log.WithField("newStart", output.Start).Info("Missing some serial port output")
		_, err := file.WriteString(fmt.Sprintf(
			"\n!=====Missing data from %d to %d=====!\n", offset, output.Start))
		if !check.NoError(err, log, "Failed to write file") {
			return offset
		}
	}
	log.Debug("Writing serial port output to file")
	_, err = file.WriteString(output.Contents)
	if !check.NoError(err, log, "Failed to write file") {
		return offset
	}

	return output.Next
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

func (shard *ShardWorker) applyInstanceMetadata(metadata *compute.Metadata, log *logrus.Entry) {
	if metadata == nil {
		return
	}
	for _, metaData := range metadata.Items {
		if metaData == nil || metaData.Value == nil {
			continue
		}
		switch metaData.Key {
		case "status":
			shard.mu.Lock()
			if *metaData.Value != shard.vmStatus {
				shard.vmStatus = *metaData.Value
				shard.vmtestStart = time.Now()
				shard.vmReset = false
			}
			if isTestRunningStatus(*metaData.Value) {
				shard.testsStarted = true
			}
			if p := shardPercent(shard.config, *metaData.Value, shard.done); p > shard.maxPercent {
				shard.maxPercent = p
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
				if shard.sharder.setKernelVersionIfUnknown(ver) && log != nil {
					log.WithField("kernelVersion", ver).Info("Updated kernel version from shard metadata")
				}
			}
		}
	}
}

func (shard *ShardWorker) handleResetTimeout(metadata *compute.Metadata) {
	if !shard.sharder.keepDeadVM {
		if shutdownOnTimeoutOverride != nil {
			shutdownOnTimeoutOverride(shard, metadata, "LTM detected test hang after reset")
		} else {
			shard.shutdownOnTimeout(metadata, "LTM detected test hang after reset")
		}
	}
	shard.setStatusAndResult("hung after reset", server.Hang)
}

func (shard *ShardWorker) shutdownOnTimeout(metadata *compute.Metadata, reason string) {
	if reason == "" {
		reason = "LTM detected test timeout"
	}
	shard.log.WithField("reason", reason).Info("Shutting down")
	shard.mu.Lock()
	shard.vmTimeout = true
	shard.mu.Unlock()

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
			err := shard.sharder.gce.SetMetadata(shard.sharder.projID, shard.zone, shard.name, metadata)
			check.NoError(err, shard.log, "Failed to set VM metadata")
			// allow some time for metadata to be set
			time.Sleep(1 * time.Second)
		}
	}
	err := shard.sharder.gce.DeleteInstance(shard.sharder.projID, shard.zone, shard.name)
	check.NoError(err, shard.log, "Failed to delete VM")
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

	prefix := fmt.Sprintf("%s/results.%s", shard.sharder.bucketSubdir, shard.resultsName)
	_, err = shard.sharder.gce.DeleteFiles(prefix)
	check.NoError(err, shard.log, "Failed to delete file")

	prefix = fmt.Sprintf("%s/summary.%s", shard.sharder.bucketSubdir, shard.resultsName)
	_, err = shard.sharder.gce.DeleteFiles(prefix)
	check.NoError(err, shard.log, "Failed to delete file")
}

// getResults fetches the test result files.
// It returns empty string if cannot find the result file in maxAttempts.
func (shard *ShardWorker) getResults() string {
	shard.log.Info("Fetching test results")
	prefix := fmt.Sprintf("%s/results.%s", shard.sharder.bucketSubdir, shard.resultsName)
	for attempts := maxAttempts; attempts > 0; attempts-- {
		resultFiles, err := shard.sharder.gce.GetFileNames(prefix)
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
	shard.mu.RUnlock()

	pct := shardPercent(shard.config, status, done)
	if maxPct > pct {
		pct = maxPct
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
