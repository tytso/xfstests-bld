/*
ShardScheduler arranges the tests and runs them in multiple shardWorkers.

The sharder parses the command line arguments sent by user, parse it into
machine understandable xfstests configs. Then it queries for GCE quotas and
spawns a suitable number of shards to run the tests. The sharder waits until
all shards finish, fetch the result files and aggregate them. An email is sent
to the user if necessary.

The TestRunManager from previous flask version is integrated into shardScheduler
now to reduce the code base.
*/
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"math/rand"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"thunk.org/gce-server/util/check"
	"thunk.org/gce-server/util/email"
	"thunk.org/gce-server/util/gcp"
	"thunk.org/gce-server/util/logging"
	"thunk.org/gce-server/util/parser"
	"thunk.org/gce-server/util/server"

	"github.com/sirupsen/logrus"
)

var (
	genResultsSummaryPath = "/usr/local/bin/gen_results_summary"
	genResultsSummaryEnv  = check.EmptyEnv
	execWorkDir           = check.RootDir
)

const defaultMonitorTimeout = 1 * time.Hour
const unknownKernelVersion = "unknown_kernel_version"

// shardingGCEClient is the subset of *gcp.Service used by initSharding,
// allowing deterministic offline unit tests of sharding behavior.
type shardingGCEClient interface {
	GetMachineTypes(projID string, names []string) (map[string]*gcp.MachineTypeInfo, error)
	GetMachineTypesInZone(projID string, zone string, names []string) (map[string]*gcp.MachineTypeInfo, error)
	GetAllRegionsQuota(projID string) ([]*gcp.RegionQuota, error)
	GetRegionQuota(projID string, region string) (*gcp.RegionQuota, error)
	GetProjectQuotas(projID string) (map[string]gcp.MetricQuota, error)
}

var _ shardingGCEClient = (*gcp.Service)(nil)

// ShardScheduler schedules tests and aggregates reports.
type ShardScheduler struct {
	mu        sync.RWMutex
	testID    string
	projID    string
	imgProjID string
	origCmd   string

	zone               string
	region             string
	gsBucket           string
	bucketSubdir       string
	gsKernel           string
	kernelVersion      string
	kernelRelease      string
	kernelArch         string
	arch               string
	reportReceiver     string
	reportFailReceiver string
	junitReceiver      string
	maxShards          int
	keepDeadVM         bool
	monitorTimeout     time.Duration
	stallGate          time.Duration
	stallGateSet       bool
	noPerTestTimeout   bool
	soakDuration       time.Duration
	hasStress          bool
	inferredFlavor     string
	testTimes          *TestTimeStore

	reportKCS   bool
	testRequest server.TaskRequest
	testResult  server.ResultType
	failed      bool

	log     *logrus.Entry
	logDir  string
	logFile string
	aggDir  string
	aggFile string

	validArgs           []string
	configs             []string
	testList            []string
	testListPath        string
	gce                 *gcp.Service
	gceShardingOverride shardingGCEClient
	quotaLedgerOverride *quotaLedger
	shards              []*ShardWorker

	aborted     atomic.Bool
	runStarted  atomic.Bool
	runDone     chan struct{}
	runDoneOnce sync.Once
	noticeOnce  sync.Once
}

// sharderMap indexes sharders by testID.
var (
	sharderMap      = make(map[string]*ShardScheduler)
	pendingSharders = make(map[string]bool)
	sharderLock     sync.Mutex
)

func reserveSharderID(testID string) bool {
	sharderLock.Lock()
	defer sharderLock.Unlock()
	if _, ok := sharderMap[testID]; ok || pendingSharders[testID] {
		return false
	}
	pendingSharders[testID] = true
	return true
}

// NewShardScheduler constructs a new sharder from a test request.
// All dir strings have a trailing / for consistency purpose,
// except for bucketSubdir.
func NewShardScheduler(c server.TaskRequest, testID string) (*ShardScheduler, error) {
	if err := check.ValidateTestID(testID); err != nil {
		return nil, fmt.Errorf("invalid testID: %w", err)
	}
	if c.Options != nil {
		if c.Options.BucketSubdir != "" {
			if err := check.ValidateBucketSubdir(c.Options.BucketSubdir); err != nil {
				return nil, fmt.Errorf("invalid bucket_subdir: %w", err)
			}
		}
		if c.Options.GsKernel != "" {
			if err := check.ValidateGSURI(c.Options.GsKernel); err != nil {
				return nil, fmt.Errorf("invalid gs_kernel: %w", err)
			}
		}
		if c.Options.Arch != "" {
			if err := check.ValidateArch(c.Options.Arch); err != nil {
				return nil, fmt.Errorf("invalid arch: %w", err)
			}
		}
		if c.Options.MonitorTimeout != "" {
			if _, err := check.ValidateMonitorTimeout(c.Options.MonitorTimeout); err != nil {
				return nil, fmt.Errorf("invalid monitor_timeout: %w", err)
			}
		}
		if c.Options.StallGate != "" {
			if _, err := check.ValidateStallGate(c.Options.StallGate); err != nil {
				return nil, fmt.Errorf("invalid stall_gate: %w", err)
			}
		}
		if c.Options.MaxShards != nil {
			if err := check.ValidateMaxShards(*c.Options.MaxShards); err != nil {
				return nil, fmt.Errorf("invalid max_shards: %w", err)
			}
		}
		if len(c.Options.TestList) > 0 {
			if err := check.ValidateTestList(c.Options.TestList); err != nil {
				return nil, fmt.Errorf("invalid test_list: %w", err)
			}
		}
		for _, addr := range []string{c.Options.ReportEmail, c.Options.ReportFailEmail, c.Options.JunitEmail} {
			if addr != "" {
				if err := check.ValidateEmailList(addr); err != nil {
					return nil, fmt.Errorf("invalid email option: %w", err)
				}
			}
		}
	}
	if !reserveSharderID(testID) {
		return nil, testIDInUseError{msg: fmt.Sprintf("testID %s is already running", testID)}
	}

	var log *logrus.Entry
	var gceSvc *gcp.Service
	var createdSharder *ShardScheduler
	registered := false
	defer func() {
		if !registered {
			if createdSharder != nil {
				createdSharder.releaseQuota()
			}
			sharderLock.Lock()
			delete(pendingSharders, testID)
			sharderLock.Unlock()
			noteLTMWorkChange()
			if gceSvc != nil {
				gceSvc.Close()
			}
			if log != nil {
				logging.CloseLog(log)
			}
		}
	}()

	logDir := logging.LTMLogDir + testID + "/"
	err := check.CreateDir(logDir)
	if err != nil {
		return nil, err
	}

	logFile := logDir + "run.log"
	log = logging.InitLogger(logFile)

	origCmd, err := parser.DecodeCmd(c.CmdLine)
	check.Panic(err, log, "Failed to decode cmdline")
	if parser.HasTestListOption(origCmd) && (c.Options == nil || len(c.Options.TestList) == 0) {
		return nil, fmt.Errorf("invalid test_list: --test-list specified in orig_cmdline but test_list option is empty")
	}

	// assume a zone looks like us-central1-f and a region looks like us-central1
	// syntax might change in the future so should add support to query for it
	zone, err := gcp.GceConfig().Get("GCE_ZONE")
	check.Panic(err, log, "Failed to get zone config")
	region := zone
	if idx := strings.LastIndex(zone, "-"); idx > 0 {
		region = zone[:idx]
	}

	projID, err := gcp.GceConfig().Get("GCE_PROJECT")
	check.Panic(err, log, "Failed to get project config")

	imgProjID, err := gcp.GceConfig().Get("GCE_IMAGE_PROJECT")
	check.Panic(err, log, "Failed to get image project")

	gsBucket, err := gcp.GceConfig().Get("GS_BUCKET")
	check.Panic(err, log, "Failed to get gs bucket config")

	bucketSubdir, _ := gcp.GceConfig().Get("BUCKET_SUBDIR")

	log.Info("Initiating test sharder")
	sharder := ShardScheduler{
		testID:    testID,
		projID:    projID,
		imgProjID: imgProjID,
		origCmd:   origCmd,

		zone:               zone,
		region:             region,
		gsBucket:           gsBucket,
		bucketSubdir:       bucketSubdir,
		gsKernel:           c.Options.GsKernel,
		kernelVersion:      unknownKernelVersion,
		kernelArch:         "",
		arch:               c.Options.Arch,
		reportReceiver:     c.Options.ReportEmail,
		reportFailReceiver: c.Options.ReportFailEmail,
		junitReceiver:      c.Options.JunitEmail,
		maxShards:        0,
		keepDeadVM:       false,
		monitorTimeout:   defaultMonitorTimeout,
		stallGate:        defaultStallGate,
		noPerTestTimeout: c.Options.NoPerTestTimeout,

		reportKCS:   false,
		testRequest: c,
		testResult:  server.DefaultResult,
		failed:      false,

		log:     log,
		logDir:  logDir,
		logFile: logFile,
		aggDir:  fmt.Sprintf("%sresults-%s-%s/", logDir, server.LTMUserName, testID),
		aggFile: fmt.Sprintf("%sresults.%s-%s", logDir, server.LTMUserName, testID),

		testList: append([]string(nil), c.Options.TestList...),
	}

	if _, err := gcp.GceConfig().Get("GCE_LTM_KEEP_DEAD_VM"); err == nil {
		sharder.keepDeadVM = true
	}
	if c.Options.BucketSubdir != "" {
		sharder.bucketSubdir = c.Options.BucketSubdir
	}
	if sharder.bucketSubdir == "" {
		sharder.bucketSubdir = "results"
	}
	err = check.ValidateBucketSubdir(sharder.bucketSubdir)
	check.Panic(err, log, "Invalid bucket_subdir")
	if sharder.reportFailReceiver == "" {
		sharder.reportFailReceiver = sharder.reportReceiver
	}
	if c.Options.MonitorTimeout != "" {
		sharder.monitorTimeout, err = check.ValidateMonitorTimeout(c.Options.MonitorTimeout)
		if err != nil {
			sharder.monitorTimeout = defaultMonitorTimeout
			sharder.log.WithField("MonitorTimeout", c.Options.MonitorTimeout).Error("Unable to parse --monitor-timeout option, using default value")
		} else {
			sharder.log.WithField("MonitorTimeout", sharder.monitorTimeout).Info("Parsed monitor timeout argument")
		}
	}
	if c.Options.StallGate != "" {
		sharder.stallGate, err = check.ValidateStallGate(c.Options.StallGate)
		if err != nil {
			sharder.stallGate = defaultStallGate
			sharder.log.WithField("StallGate", c.Options.StallGate).Error("Unable to parse --stall-gate option, using default value")
		} else {
			sharder.stallGateSet = true
			sharder.log.WithField("StallGate", sharder.stallGate).Info("Parsed stall-gate argument")
		}
	}
	if c.Options.MaxShards != nil {
		sharder.maxShards = *c.Options.MaxShards
		sharder.log.WithField("MaxShards", sharder.maxShards).Info("Using max_shards cap")
	}

	if err := sharder.writeTestListFile(); err != nil {
		log.WithError(err).Error("Failed to write test-list file")
		return nil, err
	}

	if err := sharder.resolveKernelAndConfigs(); err != nil {
		return nil, err
	}

	sharder.gce, err = gcp.NewService(sharder.gsBucket)
	check.Panic(err, log, "Failed to connect to GCE service")
	gceSvc = sharder.gce

	kconfigOpts := ""
	if c.Options != nil {
		kconfigOpts = c.Options.KConfigOpts
	}
	sharder.inferredFlavor = InferKernelFlavor(sharder.getKernelVersion(), kconfigOpts)
	sharder.testTimes = NewTestTimeStore(sharder.gce, log)
	if !sharder.noPerTestTimeout {
		sharder.testTimes.Prewarm(sharder.configs, sharder.inferredFlavor)
	}

	regionShard := !c.Options.NoRegionShard
	createdSharder = &sharder
	if err := sharder.initSharding(regionShard); err != nil {
		log.WithError(err).Error("Failed to schedule shards")
		return nil, err
	}

	if c.ExtraOptions != nil && c.ExtraOptions.Requester == server.KCSBisectStep {
		sharder.reportKCS = true
	}

	if ltmLifecycle.IsAborting() {
		return nil, errLTMAborted
	}

	sharderLock.Lock()
	delete(pendingSharders, testID)
	sharderMap[testID] = &sharder
	registered = true
	sharderLock.Unlock()
	noteLTMWorkChange()

	return &sharder, nil
}

// initSharding resolves per-config VM resource requirements via
// `gce-xfstests --no-action`, fetches GCE machine-type metadata and raw
// regional quotas, and packs configs into shards using first-fit-decreasing.
func (sharder *ShardScheduler) initSharding(regionShard bool) error {
	log := sharder.log.WithFields(logrus.Fields{
		"regionShard": regionShard,
		"region":      sharder.region,
		"zone":        sharder.zone,
		"maxShards":   sharder.maxShards,
	})
	log.Info("Initializing resource-aware sharding")

	gceClient := sharder.gceShardingOverride
	if gceClient == nil {
		gceClient = sharder.gce
	}

	probeZone := sharder.zone
	if regionShard {
		probeZone = "any"
	}
	defaultScratch := defaultScratchSizeGB()

	specs := make([]ConfigSpec, 0, len(sharder.configs))
	uniqueMTSet := make(map[string]bool)
	var uniqueMTs []string
	for _, cfg := range sharder.configs {
		args := buildProbeArgs(sharder, cfg, probeZone)
		req, err := probeConfigWithNoAction(args, defaultScratch)
		if err != nil {
			return fmt.Errorf("failed to determine resources for config %s: %w", cfg, err)
		}
		specs = append(specs, ConfigSpec{Config: cfg, Req: req})
		if !uniqueMTSet[req.MachineType] {
			uniqueMTSet[req.MachineType] = true
			uniqueMTs = append(uniqueMTs, req.MachineType)
		}
	}

	var mtInfos map[string]*gcp.MachineTypeInfo
	var err error
	if regionShard {
		mtInfos, err = gceClient.GetMachineTypes(sharder.projID, uniqueMTs)
	} else {
		mtInfos, err = gceClient.GetMachineTypesInZone(sharder.projID, sharder.zone, uniqueMTs)
	}
	if err != nil {
		return fmt.Errorf("failed to query GCE machine types: %w", err)
	}

	availZones := make(map[string]map[string]bool, len(uniqueMTs))
	for i := range specs {
		mt := specs[i].Req.MachineType
		info, ok := mtInfos[mt]
		if !ok || info == nil || info.CPUs <= 0 || len(info.Zones) == 0 {
			if !regionShard {
				return fmt.Errorf("machine type %q (required for %s) is not available in zone %s",
					mt, specs[i].Config, sharder.zone)
			}
			return fmt.Errorf("machine type %q (required for %s) is not available in any GCE zone in project %s",
				mt, specs[i].Config, sharder.projID)
		}
		specs[i].Req.CPUs = info.CPUs
		specs[i].Req.MemoryMB = info.MemoryMB
		if info.Family != "" {
			specs[i].Req.CPUFamily = info.Family
		}
		availZones[mt] = info.Zones
	}

	var avoidZones map[string]bool
	continent := ""
	if regionShard {
		continent = strings.Split(sharder.region, "-")[0]
		if content, readErr := os.ReadFile(avoidZonesPath); readErr == nil {
			avoidZones = parseAvoidZones(string(content))
		}
	}

	ledger := sharder.quotaLedger()
	ledger.scheduleMu.Lock()
	plans, resIDs, err := func() ([]ShardPlan, []uint64, error) {
		defer ledger.scheduleMu.Unlock()

		var regions []*gcp.RegionQuota
		if regionShard {
			regions, err = gceClient.GetAllRegionsQuota(sharder.projID)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to query GCE regional quotas: %w", err)
			}
		} else {
			rq, qErr := gceClient.GetRegionQuota(sharder.projID, sharder.region)
			if qErr != nil {
				return nil, nil, fmt.Errorf("failed to query GCE quota for region %s: %w", sharder.region, qErr)
			}
			if rq == nil {
				return nil, nil, fmt.Errorf("GCE region %s has no quota information", sharder.region)
			}
			if !slices.Contains(rq.Zones, sharder.zone) {
				return nil, nil, fmt.Errorf("GCE zone %s is not available", sharder.zone)
			}
			rq = rq.Clone()
			rq.Zones = []string{sharder.zone}
			regions = []*gcp.RegionQuota{rq}
		}

		globalQuotas, qErr := gceClient.GetProjectQuotas(sharder.projID)
		if qErr != nil {
			log.WithError(qErr).Warn("Failed to query project-level quotas; continuing with regional quotas only")
		}

		adjRegions, adjGlobal, activeByRegion := ledger.ApplyAndCount(regions, globalQuotas)
		plans, pErr := planShardsWithSpread(specs, adjRegions, adjGlobal, availZones, continent, avoidZones, sharder.maxShards, activeByRegion, rand.Shuffle, rand.Float64)
		if pErr != nil {
			return nil, nil, pErr
		}
		resIDs := ledger.Reserve(plans, regions)
		return plans, resIDs, nil
	}()
	if err != nil {
		return err
	}

	allShards := make([]*ShardWorker, 0, len(plans))
	for i, plan := range plans {
		shardID := string(rune(i)/26+'a') + string(rune(i)%26+'a')
		cfgStr := strings.Join(plan.Configs, ",")
		shard := NewShardWorker(sharder, shardID, cfgStr, plan.Zone, plan.Req)
		if i < len(resIDs) {
			shard.quotaLedger = ledger
			shard.reservationID = resIDs[i]
		}
		allShards = append(allShards, shard)
	}

	sharder.shards = allShards
	return nil
}

func (sharder *ShardScheduler) quotaLedger() *quotaLedger {
	if sharder != nil && sharder.quotaLedgerOverride != nil {
		return sharder.quotaLedgerOverride
	}
	return defaultQuotaLedger
}

func (sharder *ShardScheduler) releaseQuota() {
	if sharder == nil {
		return
	}
	for _, shard := range sharder.shards {
		shard.releaseQuota()
	}
}

// Get information about the kernel so that each gce-xfstests invocation
// doesn't have to replicate this work.
func (sharder *ShardScheduler) getKernelInfo() {
	sharder.kernelArch = ""
	sharder.kernelRelease = ""
	if sharder.gsKernel == "" {
		return
	}
	if err := check.ValidateGSURI(sharder.gsKernel); err != nil {
		sharder.log.WithError(err).Error("Refusing to query invalid gsKernel URI")
		return
	}
	cmd := exec.Command(gceXfstestsPath, "get-kernel-info", sharder.gsKernel)
	if len(gceXfstestsEnv) > 0 {
		cmd.Env = os.Environ()
		for k, v := range gceXfstestsEnv {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	stdout := new(bytes.Buffer)
	stderr := new(bytes.Buffer)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if !check.NoError(err, sharder.log, "Failed to get kernel information") {
		sharder.log.Errorf("Failure text: %s",
			strings.TrimSuffix(stderr.String(), "\n"))
		return
	}
	for _, v := range strings.Split(stdout.String(), "\n") {
		key, val, ok := strings.Cut(v, "=")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		if key == "KERNEL_ARCH" {
			sharder.kernelArch = val
		} else if key == "KERNEL_VERSION" && val != "" {
			if err := check.ValidateTestID(val); err != nil {
				sharder.log.WithField("kernelVersion", val).WithError(err).Warn("Ignoring invalid kernel version from get-kernel-info")
			} else {
				sharder.setKernelVersion(val)
			}
		} else if key == "KERNEL_RELEASE" && val != "" {
			if err := check.ValidateTestID(val); err != nil {
				sharder.log.WithField("kernelRelease", val).WithError(err).Warn("Ignoring invalid kernel release from get-kernel-info")
			} else {
				sharder.kernelRelease = val
			}
		}
	}
}

// effectiveKernelVersion returns the kernel version string used when
// expanding conditional configuration .list files, falling back to
// kernelRelease when kernelVersion is a non-numeric tag (such as
// "next-YYYYMMDD"). Returns "" when unknown.
func (sharder *ShardScheduler) effectiveKernelVersion() string {
	ver := sharder.getKernelVersion()
	if _, ok := parser.ParseKernelVersion(ver); ok {
		return ver
	}
	if sharder.kernelRelease != "" {
		if _, ok := parser.ParseKernelVersion(sharder.kernelRelease); ok {
			return sharder.kernelRelease
		}
	}
	if ver == unknownKernelVersion {
		return ""
	}
	return ver
}

// effectiveArch returns the target architecture used when expanding
// conditional configuration .list files, preferring the detected kernelArch
// when unambiguous and falling back to the request's --arch option.
func (sharder *ShardScheduler) effectiveArch() string {
	if _, _, ok := parser.CanonicalArch(sharder.kernelArch); ok {
		return sharder.kernelArch
	}
	if _, _, ok := parser.CanonicalArch(sharder.arch); ok {
		return sharder.arch
	}
	return ""
}

// writeTestListFile persists the request's custom test list to a per-run
// file under logDir so both resource probes and shard launches can pass
// --test-list to gce-xfstests.
func (sharder *ShardScheduler) writeTestListFile() error {
	if len(sharder.testList) == 0 {
		return nil
	}
	path := sharder.logDir + "test-list"
	content := strings.Join(sharder.testList, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		return fmt.Errorf("failed to write test-list file: %w", err)
	}
	sharder.testListPath = path
	return nil
}

// resolveKernelAndConfigs fetches kernel metadata before expanding config
// .list files so kernel-version and architecture conditionals see the target
// kernel's attributes.
func (sharder *ShardScheduler) resolveKernelAndConfigs() error {
	sharder.getKernelInfo()

	if !parser.HasGroupIndex() {
		sharder.log.Warn("No xfstests group.list files found; skipping server-side group name validation")
	}
	validArgs, configs, err := getConfigs(sharder.origCmd, parser.Options{
		KernelVersion: sharder.effectiveKernelVersion(),
		KernelArch:    sharder.effectiveArch(),
		Warnf:         sharder.log.Warnf,
	})
	if err != nil {
		sharder.log.WithError(err).Error("Failed to parse config from origCmd")
		return fmt.Errorf("invalid test configuration: %w", err)
	}
	sharder.validArgs = validArgs
	sharder.configs = configs
	sharder.soakDuration, sharder.hasStress = ParseRunModifiers(sharder.origCmd, sharder.validArgs)
	return nil
}

// getConfigs calls the parser to extract the valid args and configs from
// the raw cmdline.
func getConfigs(origCmd string, opts parser.Options) ([]string, []string, error) {
	validArgs, configs, err := parser.CmdWithOptions(origCmd, opts)
	if err != nil {
		return []string{}, []string{}, err
	}
	fsNames := make([]string, 0, len(configs))
	for fs := range configs {
		fsNames = append(fsNames, fs)
	}
	sort.Strings(fsNames)

	configStrings := []string{}
	for _, fs := range fsNames {
		for _, cfg := range configs[fs] {
			configStrings = append(configStrings, fs+"/"+cfg)
		}
	}
	return validArgs, configStrings, nil
}

func (sharder *ShardScheduler) isAborted() bool {
	if ltmLifecycle.IsAborting() {
		return true
	}
	return sharder.aborted.Load()
}

func (sharder *ShardScheduler) ensureRunDone() chan struct{} {
	sharder.mu.Lock()
	defer sharder.mu.Unlock()
	if sharder.runDone == nil {
		sharder.runDone = make(chan struct{})
	}
	return sharder.runDone
}

func (sharder *ShardScheduler) markRunDone() {
	ch := sharder.ensureRunDone()
	sharder.runDoneOnce.Do(func() {
		close(ch)
	})
}

func (sharder *ShardScheduler) sendAbortNoticeOnce() {
	sharder.noticeOnce.Do(func() {
		if sharder.reportKCS {
			// Bisection step: KCS sends a single notice for the bisection.
			return
		}
		subject := fmt.Sprintf("xfstests LTM run %s aborted by LTM shutdown", sharder.testID)
		body := fmt.Sprintf("LTM test run %s was aborted because the LTM server was shut down with --abort.\n", sharder.testID)
		sendLTMAbortNotice(sharder.log, sharder.reportFailReceiver, subject, body)
	})
}

// Run starts all the shards in a separate go routine.
func (sharder *ShardScheduler) Run() {
	sharder.log.Debug("Starting sharder")
	var wg sync.WaitGroup

	sharder.ensureRunDone()
	sharder.runStarted.Store(true)
	defer sharder.markRunDone()

	defer logging.CloseLog(sharder.log)

	defer email.ReportFailureFunc(sharder.log, sharder.logFile, sharder.reportFailReceiver, func() string {
		return fmt.Sprintf("xfstests failure %s-%s %s", server.LTMUserName, sharder.testID, sharder.getKernelVersion())
	})

	defer sharder.clean()

	if sharder.reportKCS {
		defer func() {
			if !sharder.isAborted() {
				sharder.sendKCSReport()
			}
		}()
	}

	defer func() {
		if !sharder.isAborted() {
			sharder.sendWatcherResult()
		}
	}()

	for _, shard := range sharder.shards {
		wg.Add(1)
		go shard.Run(&wg)
	}
	wg.Wait()

	if sharder.isAborted() {
		sharder.log.Info("Sharder aborted by LTM shutdown; skipping result aggregation")
		sharder.sendAbortNoticeOnce()
		return
	}

	sharder.log.Debug("All shards finished")
	sharder.finish()
}

func (sharder *ShardScheduler) getKernelVersion() string {
	sharder.mu.RLock()
	defer sharder.mu.RUnlock()
	return sharder.kernelVersion
}

func (sharder *ShardScheduler) setKernelVersion(v string) {
	sharder.mu.Lock()
	sharder.kernelVersion = v
	sharder.mu.Unlock()
}

func (sharder *ShardScheduler) setKernelVersionIfUnknown(v string) bool {
	if err := check.ValidateTestID(v); err != nil {
		return false
	}
	sharder.mu.Lock()
	defer sharder.mu.Unlock()
	if sharder.kernelVersion != "" && sharder.kernelVersion != unknownKernelVersion {
		return false
	}
	sharder.kernelVersion = v
	return true
}

func (sharder *ShardScheduler) getResult() server.ResultType {
	sharder.mu.RLock()
	defer sharder.mu.RUnlock()
	return sharder.testResult
}

func (sharder *ShardScheduler) setResult(r server.ResultType) {
	sharder.mu.Lock()
	sharder.testResult = r
	sharder.mu.Unlock()
}

func (sharder *ShardScheduler) timeoutContext() ShardTimeoutContext {
	mt := sharder.monitorTimeout
	if mt <= 0 {
		mt = defaultMonitorTimeout
	}
	return ShardTimeoutContext{
		MonitorTimeout:   mt,
		NoPerTestTimeout: sharder.noPerTestTimeout,
		SoakDuration:     sharder.soakDuration,
		HasStress:        sharder.hasStress,
	}
}

func (sharder *ShardScheduler) effectiveStallGate() time.Duration {
	if sharder.stallGateSet {
		return sharder.stallGate
	}
	if sharder.stallGate > 0 {
		return sharder.stallGate
	}
	return defaultStallGate
}

func (sharder *ShardScheduler) getInferredFlavor() string {
	sharder.mu.RLock()
	defer sharder.mu.RUnlock()
	return sharder.inferredFlavor
}

func (sharder *ShardScheduler) setInferredFlavorIfEmpty(flavor string) {
	if flavor == "" {
		return
	}
	sharder.mu.Lock()
	if sharder.inferredFlavor == "" {
		sharder.inferredFlavor = flavor
	}
	sharder.mu.Unlock()
}

// Info returns structured sharder information.
func (sharder *ShardScheduler) Info() server.SharderInfo {
	sharder.mu.RLock()
	kernelVersion := sharder.kernelVersion
	result := sharder.testResult
	sharder.mu.RUnlock()

	info := server.SharderInfo{
		ID:            sharder.testID,
		Command:       sharder.origCmd,
		KernelVersion: kernelVersion,
		KernelArch:    sharder.kernelArch,
		NumShards:     len(sharder.shards),
		Result:        result.String(),
	}

	for _, shard := range sharder.shards {
		info.ShardInfo = append(info.ShardInfo, shard.Info())
	}
	info.Percent = sharderPercent(info.ShardInfo)

	return info
}

// finish aggregates results and upload a tarball to gs bucket.
// panic and send an email to user if no results available.
func (sharder *ShardScheduler) finish() {
	sharder.log.Debug("Finishing sharder")

	sharder.aggResults()
	sharder.createInfo()
	sharder.createRunStats()
	sharder.genResultsSummary()

	if !sharder.reportKCS {
		sharder.emailReport()
	}

	sharder.packResults()
}

// aggResults looks for results file from each shard and aggregates them.
func (sharder *ShardScheduler) aggResults() {
	err := check.CreateDir(sharder.aggDir)
	check.Panic(err, sharder.log, "Failed to create dir")

	hasResults := false
	for _, shard := range sharder.shards {
		log := sharder.log.WithFields(logrus.Fields{
			"shardID":            shard.shardID,
			"unpackedResultsDir": shard.unpackedResultsDir,
		})
		log.Debug("Moving shard result files into aggregate folder")
		shardHasResults := false

		if check.DirExists(shard.unpackedResultsDir) {
			err := os.RemoveAll(sharder.aggDir + shard.shardID)
			check.Panic(err, log, "Failed to remove dir")

			err = os.Rename(shard.unpackedResultsDir, sharder.aggDir+shard.shardID)
			check.Panic(err, log, "Failed to move dir")

			shardHasResults = true
			hasResults = true
		}

		if check.FileExists(shard.serialOutputPath) {
			err := os.RemoveAll(sharder.aggDir + shard.shardID + ".serial")
			check.Panic(err, log, "Failed to remove dir")

			err = os.Rename(shard.serialOutputPath, sharder.aggDir+shard.shardID+".serial")
			check.Panic(err, log, "Failed to move dir")

			shardHasResults = true
			hasResults = true
		}

		if !shardHasResults {
			log.Warn("Shard has no results available")
		}
	}
	if !hasResults {
		if len(sharder.shards) == 0 {
			sharder.log.Error("No shard created any results or serial dumps before exiting")
			sharder.log.Panic("No results available for any of the shards")
		}
		sharder.log.Error("No shard created any results or serial dumps before exiting")
		sharder.failed = true
	}

	for _, config := range []string{"runtests.log", "cmdline", "summary", "failures", "run-stats",
		"testrunid", "kernel_version"} {
		sharder.concatResults(config)
	}

	for _, shard := range sharder.shards {
		if v := sharder.getKernelVersion(); v != "" && v != unknownKernelVersion {
			break
		}
		kernelVersionFile := fmt.Sprintf("%s%s/kernel_version", sharder.aggDir, shard.shardID)
		if check.FileExists(kernelVersionFile) {
			content, err := check.ReadLines(kernelVersionFile)
			if !check.NoError(err, sharder.log, "Failed to read file") || len(content) == 0 {
				continue
			}
			if !sharder.setKernelVersionIfUnknown(content[0]) {
				sharder.log.WithField("kernelVersion", content[0]).Warn("Ignoring invalid kernel_version from shard")
				continue
			}
		}
	}
}

// concatResults aggregate all shard files of a given file type by producing
// a concatenated file at the top level of the aggregate results directory.
// If test result is not found for any shard, testResult is set to unknown.
func (sharder *ShardScheduler) concatResults(filename string) {
	log := sharder.log.WithField("resultFile", filename)
	log.Info("Cancatenating shard result file")

	file, err := os.Create(sharder.aggDir + filename)
	check.Panic(err, log, "Failed to create file")

	defer file.Close()

	fmt.Fprintf(file, "LTM aggregate file for %s\n", filename)
	fmt.Fprintf(file, "Test run ID %s\n", sharder.testID)
	fmt.Fprintf(file, "Aggregate results from %d shards\n", len(sharder.shards))

	for _, shard := range sharder.shards {
		shardLog := log.WithField("shardID", shard.shardID)
		fmt.Fprintf(file, "\n============SHARD %s============\n", shard.shardID)
		fmt.Fprintf(file, "============CONFIG: %s\n\n", shard.config)
		shardFile := fmt.Sprintf("%s%s/%s", sharder.aggDir, shard.shardID, filename)
		if check.FileExists(shardFile) {
			sourceFile, err := os.Open(shardFile)
			if check.NoError(err, shardLog, "Failed to open file") {
				_, err = io.Copy(file, sourceFile)
				check.NoError(err, shardLog, "Failed to copy file")

				sourceFile.Close()
			}
		} else {
			shardLog.Warn("Failed to find shard result file")
			fmt.Fprintf(file, "Could not open/read file %s for shard %s\n", filename, shard.shardID)
		}
		fmt.Fprintf(file, "\n==========END SHARD %s==========\n", shard.shardID)
	}
}

// createInfo creates an ltm-info file and an ltm_logs directory.
func (sharder *ShardScheduler) createInfo() {
	sharder.log.Info("Creating LTM info")
	ltmLogDir := sharder.aggDir + "ltm_logs/"
	err := check.CreateDir(ltmLogDir)
	if !check.NoError(err, sharder.log, "Failed to create dir") {
		return
	}

	file, err := os.Create(sharder.aggDir + "ltm-info")
	if !check.NoError(err, sharder.log, "Failed to create file") {
		return
	}

	defer file.Close()

	fmt.Fprintf(file, "LTM test run ID %s\n", sharder.testID)
	fmt.Fprintf(file, "Original command: %s\n", sharder.origCmd)
	fmt.Fprintf(file, "Aggregate results from %d shards\n", len(sharder.shards))
	fmt.Fprint(file, "SHARD INFO:\n\n")

	for _, shard := range sharder.shards {
		fmt.Fprintf(file, "SHARD %s\n", shard.shardID)
		fmt.Fprintf(file, "instance name: %s\n", shard.name)
		fmt.Fprintf(file, "split config: %s\n", shard.config)
		if shard.req.MachineType != "" {
			fmt.Fprintf(file, "machine type: %s (%d vCPUs, %d MB RAM, %d GB SSD, %d GB local SSD)\n",
				shard.req.MachineType, shard.req.CPUs, shard.req.MemoryMB, shard.req.SSDGB, shard.req.LocalSSDGB)
		}
		fmt.Fprintf(file, "gce command executed: %v\n", shard.args)
		shard.mu.RLock()
		events := append([]shardEventRecord(nil), shard.eventHistory...)
		needCmdLog := shard.testResult != server.DefaultResult || len(shard.missingConfigs) > 0 || len(shard.incompleteConfigs) > 0
		shard.mu.RUnlock()
		if len(events) > 0 {
			fmt.Fprint(file, "monitor events:\n")
			for _, ev := range events {
				fmt.Fprintf(file, "  %s %s\n", ev.When.Format(time.RFC3339), ev.Summary)
			}
		}
		fmt.Fprint(file, "\n")
		if shard.cmdLogPath != "" && check.FileExists(shard.cmdLogPath) {
			if needCmdLog || !check.DirExists(sharder.aggDir+shard.shardID) {
				err = check.CopyFile(ltmLogDir+shard.shardID+".cmdlog", shard.cmdLogPath)
				check.NoError(err, sharder.log, "Failed to copy shard cmdlog")
			}
		}
	}

	if sharder.testListPath != "" && check.FileExists(sharder.testListPath) {
		err = check.CopyFile(ltmLogDir+"test-list", sharder.testListPath)
		check.NoError(err, sharder.log, "Failed to copy test-list")
	}

	sharder.log.Info("Finished creating ltm-info")
}

func (sharder *ShardScheduler) createRunStats() {
	sharder.log.Info("Creating LTM run stats")
	file, err := os.Create(sharder.aggDir + "ltm-run-stats")
	if err != nil {
		sharder.log.Error("Failed to create file")
		return
	}
	defer file.Close()

	fmt.Fprintf(file, "TESTRUNID: %s-%s\n", server.LTMUserName, sharder.testID)
	fmt.Fprintf(file, "CMDLINE: %s\n", sharder.origCmd)

}

/*
genResultsSummary generates the test result summary and determines the test
result status.

It calls gen_results_summary on the aggregated JUnit XML files and inspects
per-shard completeness, setup errors, and structured XML failure/error counts.
The final testResult is:

  - Fail:  any test failure (including flakes), runtime test error/timeout/abort,
    or shard crash/hang occurred;
  - Error: no Fail above, and any shard failed to launch, was aborted before tests
    started, had missing configs, or hit a config setup error;
  - Pass:  all assigned configs completed or cleanly skipped without failures.

If any shard has problems or missing/incomplete configs, append per-config
details and sharder info to the report file.
*/
func (sharder *ShardScheduler) genResultsSummary() {
	sharder.log.Info("Creating LTM test result summary")
	cmd := exec.Command(genResultsSummaryPath, sharder.aggDir, "--output_file", sharder.aggDir+"report", "--merge_file", sharder.aggDir+"results.xml", "--check_failure")

	cmdLog := sharder.log.WithField("cmd", cmd.String())
	w := cmdLog.Writer()
	defer w.Close()
	summaryErr := check.LimitedRun(cmd, execWorkDir, genResultsSummaryEnv, w, w)
	if !check.NoError(summaryErr, cmdLog, "Failed to run python script gen_results_summary") {
		sharder.failed = true
	}

	reportFailedExists := false
	_, err := os.Stat(sharder.aggDir + "report.failed")
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		reportFailedExists = true
		sharder.failed = true
	}

	var testFailure, testError, reportInfo bool
	var problemLines []string

	for _, shard := range sharder.shards {
		shard.mu.RLock()
		inspected := shard.resultsInspected
		shard.mu.RUnlock()
		if !inspected {
			shardAggDir := sharder.aggDir + shard.shardID
			if check.DirExists(shardAggDir) {
				shard.evaluateUnpackedResults(shardAggDir, false)
			} else {
				shard.handleMissingTarball()
			}
		}

		shard.mu.RLock()
		res := shard.testResult
		vmStatus := shard.vmStatus
		shutdownReason := shard.shutdownReason
		missing := append([]string(nil), shard.missingConfigs...)
		incomplete := append([]string(nil), shard.incompleteConfigs...)
		tdWarnings := append([]string(nil), shard.testDirWarnings...)
		setupErrs := len(shard.setupErrors)
		xmlSum := shard.xmlSummary
		shard.mu.RUnlock()

		switch res {
		case server.DefaultResult:
			// do nothing, won't fallthrough like in C
		case server.Error:
			testError = true
			reportInfo = true
			sharder.failed = true
		case server.Pass:
			fallthrough
		case server.Fail:
			sharder.log.Error("shard may not produce a pass or fail result")
		default:
			testFailure = true
			reportInfo = true
			sharder.failed = true
		}

		if xmlSum.totalFailures > 0 || xmlSum.hasRuntimeError {
			testFailure = true
		}
		if xmlSum.hasHardFailure || xmlSum.hasRuntimeError {
			sharder.failed = true
		}
		if len(missing) > 0 || len(incomplete) > 0 {
			reportInfo = true
			sharder.failed = true
		}
		if len(missing) > 0 || setupErrs > 0 || xmlSum.xmlParseErrors > 0 {
			testError = true
			sharder.failed = true
		}

		missingReason := vmStatus
		if missingReason == "" || missingReason == "finished" || missingReason == "finished with missing configs" {
			missingReason = "no results.xml produced"
		}
		for _, cfg := range missing {
			problemLines = append(problemLines, fmt.Sprintf("missing results: shard %s, config %s (%s)", shard.shardID, cfg, missingReason))
		}
		if len(missing) > 0 && len(tdWarnings) > 0 {
			for _, warn := range tdWarnings {
				problemLines = append(problemLines, fmt.Sprintf("TEST_DIR warning: shard %s: %s", shard.shardID, warn))
			}
		}

		incompleteReason := "config did not complete"
		if shutdownReason != "" {
			incompleteReason = "shutdown_reason: " + shutdownReason
		} else if xmlSum.hasTimeoutOrAbort {
			incompleteReason = "test VM timed out or aborted"
		}
		for _, cfg := range incomplete {
			problemLines = append(problemLines, fmt.Sprintf("incomplete results: shard %s, config %s (%s)", shard.shardID, cfg, incompleteReason))
		}
	}

	if summaryErr != nil && !testFailure {
		testError = true
	}
	if reportFailedExists && !testFailure && !testError {
		testFailure = true
	}

	if testFailure {
		sharder.setResult(server.Fail)
	} else if testError {
		sharder.setResult(server.Error)
	} else {
		sharder.setResult(server.Pass)
	}

	reportPath := sharder.aggDir + "report"
	reportExisted := check.FileExists(reportPath)
	if reportInfo || !reportExisted {
		file, err := os.OpenFile(reportPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
		if !check.NoError(err, sharder.log, "failed to open report file") {
			return
		}
		defer file.Close()

		if !reportExisted {
			fmt.Fprintf(file, "TESTRUNID: %s-%s\n", server.LTMUserName, sharder.testID)
			fmt.Fprintf(file, "KERNEL:    %s\n", sharder.getKernelVersion())
			fmt.Fprintf(file, "CMDLINE:   %s\n\n", sharder.origCmd)
			fmt.Fprint(file, "No test results were generated by any shard.\n")
		}
		if len(problemLines) > 0 {
			fmt.Fprint(file, "\n")
			for _, line := range problemLines {
				fmt.Fprintln(file, line)
			}
		}
		if reportInfo {
			fmt.Fprintf(file, "\nSome shard finished with problems:\n%s", sharder.Info().String())
		}
	}
}

// emailReport sends the email.
func (sharder *ShardScheduler) emailReport() {
	kernelVersion := sharder.getKernelVersion()
	if sharder.reportReceiver == "" && sharder.reportFailReceiver == "" {
		sharder.log.Info("Skipping e-mail report")
	} else {
		subject := fmt.Sprintf("xfstests results %s-%s %s", server.LTMUserName, sharder.testID, kernelVersion)

		b, err := ioutil.ReadFile(sharder.aggDir + "report")
		content := string(b)
		if !check.NoError(err, sharder.log, "Failed to read the report file") {
			content = "Unable to generate test summary report"
			sharder.failed = true
		}

		emailReceiver := sharder.reportReceiver
		if sharder.failed {
			emailReceiver = sharder.reportFailReceiver
			sharder.log.Info("Sharder found failure")
		}

		if emailReceiver != "" {
			sharder.log.Info("Sending e-mail report to " + emailReceiver)
			err = email.Send(subject, content, emailReceiver)
			check.Panic(err, sharder.log, "Failed to send the report email")
		} else {
			sharder.log.Info("Skipping e-mail report")
		}
	}

	if sharder.junitReceiver == "" {
		sharder.log.Info("Skipping junit file e-mail")
	} else {
		sharder.log.Info("Sending junit file e-mail")
		subject := fmt.Sprintf("xfstests junit results %s-%s %s", server.LTMUserName, sharder.testID, kernelVersion)

		b, err := ioutil.ReadFile(sharder.aggDir + "results.xml")
		content := string(b)
		if !check.NoError(err, sharder.log, "Failed to read the results xml file") {
			content = "Unable to generate combined junit file"
		}

		err = email.Send(subject, content, sharder.junitReceiver)
		check.Panic(err, sharder.log, "Failed to send the junit email")
	}
}

func splitParentTestID(testID string) (parent string, suffix string, ok bool) {
	idx := strings.LastIndex(testID, "-")
	if idx <= 0 || idx == len(testID)-1 {
		return "", "", false
	}
	return testID[:idx], testID[idx+1:], true
}

func (sharder *ShardScheduler) bisectReportRequest() (server.TaskRequest, error) {
	parentID, _, ok := splitParentTestID(sharder.testID)
	if !ok {
		return server.TaskRequest{}, fmt.Errorf("cannot extract parent bisect testID from %q", sharder.testID)
	}
	req := sharder.testRequest
	var extraCopy server.InternalOptions
	if req.ExtraOptions != nil {
		extraCopy = *req.ExtraOptions
	}
	extraCopy.TestID = parentID
	res := sharder.getResult()
	if res == server.DefaultResult {
		res = server.Error
	}
	extraCopy.TestResult = res
	extraCopy.Requester = server.LTMBisectStep
	req.ExtraOptions = &extraCopy
	return req, nil
}

func (sharder *ShardScheduler) sendKCSReport() {
	req, err := sharder.bisectReportRequest()
	check.Panic(err, sharder.log, "Failed to build bisect step report")

	if err := sendInternalRequestLTM(ltmLifecycle.AbortContext(), req, sharder.log, true); err != nil {
		if sharder.isAborted() || errors.Is(err, context.Canceled) {
			sharder.log.Info("Bisect step report canceled by LTM abort")
			return
		}
		sharder.log.WithError(err).Panic(err.Error())
	}
}

func (sharder *ShardScheduler) sendWatcherResult() {
	res := sharder.getResult()
	if res == server.DefaultResult {
		res = server.Error
	}
	UpdateWatcherTest(sharder.testID, res)
}

// packResults packs the aggregared files after copying the sharder's log file into it.
func (sharder *ShardScheduler) packResults() {
	sharder.log.Info("Packing aggregated files")
	sharder.log.Info("Copying sharder log file")

	logging.Sync(sharder.log)
	aggLogFile := sharder.aggDir + "ltm_logs/run.log"
	err := check.CopyFile(aggLogFile, sharder.logFile)
	if err != nil {
		check.Panic(err, sharder.log, "Failed to copy sharder log file")
	}

	cmd := exec.Command("tar", "-cf", sharder.aggFile+".tar", "-C", sharder.aggDir, ".")
	cmdLog := sharder.log.WithField("cmd", cmd.Args)
	w1 := cmdLog.Writer()
	defer w1.Close()
	err = check.Run(cmd, execWorkDir, check.EmptyEnv, w1, w1)
	if !check.NoError(err, cmdLog, "Failed to create tarball") {
		return
	}

	cmd = exec.Command("xz", "-6ef", sharder.aggFile+".tar")
	cmdLog = sharder.log.WithField("cmd", cmd.Args)
	w2 := cmdLog.Writer()
	defer w2.Close()
	err = check.Run(cmd, execWorkDir, check.EmptyEnv, w2, w2)
	if !check.NoError(err, cmdLog, "Failed to create xz compressed tarball") {
		return
	}
	defer os.Remove(sharder.aggFile + ".tar.xz")

	sharder.log.Info("Uploading repacked results tarball")
	kernelVersion := sharder.getKernelVersion()
	if err := check.ValidateTestID(kernelVersion); err != nil {
		sharder.log.WithField("kernelVersion", kernelVersion).WithError(err).Warn("Invalid kernelVersion when packing results, using default")
		kernelVersion = unknownKernelVersion
	}

	gsPath := fmt.Sprintf("%s/results.%s-%s.%s.tar.xz", sharder.bucketSubdir, server.LTMUserName, sharder.testID, kernelVersion)
	err = sharder.uploadFile(sharder.aggFile+".tar.xz", gsPath)
	check.Panic(err, sharder.log, "Failed to upload results tarball")

	if check.FileExists(sharder.aggDir + "results.xml") {
		gsPath = fmt.Sprintf("%s/results.%s-%s.%s.xml", sharder.bucketSubdir, server.LTMUserName, sharder.testID, kernelVersion)
		err = sharder.uploadFile(sharder.aggDir+"results.xml", gsPath)
		check.Panic(err, sharder.log, "Failed to upload junit file")
	} else {
		sharder.log.Warn("No combined results.xml generated, skipping junit XML upload")
	}

	if _, err := gcp.GceConfig().Get("GCE_UPLOAD_SUMMARY"); err == nil {
		gsPath = fmt.Sprintf("%s/summary.%s-%s.%s.txt", sharder.bucketSubdir, server.LTMUserName, sharder.testID, kernelVersion)
		err = sharder.uploadFile(sharder.aggDir+"summary", gsPath)
		check.Panic(err, sharder.log, "Failed to upload results summary")
	}
}

var uploadFileOverride func(localPath string, gsPath string) error

func (sharder *ShardScheduler) uploadFile(localPath string, gsPath string) error {
	if uploadFileOverride != nil {
		return uploadFileOverride(localPath, gsPath)
	}
	return sharder.gce.UploadFile(localPath, gsPath)
}

func onerunObjectName(gsBucket string, gsKernel string) (string, bool) {
	if gsBucket == "" || !strings.Contains(gsKernel, "-onerun") {
		return "", false
	}
	if err := check.ValidateGSURI(gsKernel); err != nil {
		return "", false
	}
	prefix := "gs://" + gsBucket + "/"
	if !strings.HasPrefix(gsKernel, prefix) {
		return "", false
	}
	obj := strings.TrimPrefix(gsKernel, prefix)
	if obj == "" {
		return "", false
	}
	return obj, true
}

// clean removes local result and log files.
func (sharder *ShardScheduler) clean() {
	sharder.log.Info("Cleaning up sharder resources")
	sharder.releaseQuota()

	if objName, ok := onerunObjectName(sharder.gsBucket, sharder.gsKernel); ok && sharder.gce != nil {
		sharder.log.WithField("gsKernel", sharder.gsKernel).Info("Delete onerun kernel image")
		_, err := sharder.gce.DeleteFiles(objName)
		check.NoError(err, sharder.log, "Failed to delete onerun kernel image")
	}
	sharderLock.Lock()
	delete(sharderMap, sharder.testID)
	sharderLock.Unlock()
	noteLTMWorkChange()

	sharder.log.Info("Remove local aggregate results")
	os.RemoveAll(sharder.aggDir)
	if sharder.gce != nil {
		sharder.gce.Close()
	}
}

// SharderStatus returns the info for running sharders.
func SharderStatus() []server.SharderInfo {
	sharderLock.Lock()
	sharders := make([]*ShardScheduler, 0, len(sharderMap))
	for _, v := range sharderMap {
		sharders = append(sharders, v)
	}
	sharderLock.Unlock()

	infoList := make([]server.SharderInfo, 0, len(sharders))
	for _, v := range sharders {
		infoList = append(infoList, v.Info())
	}
	sort.Slice(infoList, func(i, j int) bool {
		return infoList[i].ID < infoList[j].ID
	})
	return infoList
}

func activeOrPendingSharderCount() int {
	sharderLock.Lock()
	defer sharderLock.Unlock()
	return len(sharderMap) + len(pendingSharders)
}
