package main

import (
	"encoding/json"
	"fmt"
	"io/ioutil"

	"thunk.org/gce-server/util/check"
	"thunk.org/gce-server/util/gcp"
	"thunk.org/gce-server/util/logging"
	"thunk.org/gce-server/util/server"
)

type JsonSharder struct {
	TestID  string
	ProjID  string
	OrigCmd string

	GitRepo  string
	CommitID string
	CallKCS  bool

	Zone           string
	Region         string
	GsBucket       string
	BucketSubdir   string
	GsKernel       string
	KernelVersion  string
	ReportReceiver string
	MaxShards      int
	KeepDeadVM     bool

	LogDir  string
	LogFile string
	AggDir  string
	AggFile string

	ValidArgs []string
	Configs   []string
	Shards    []JsonShard
}

type JsonShard struct {
	ShardID            string
	Name               string
	Zone               string
	Config             string
	Args               []string
	LogPath            string
	CmdLogPath         string
	SerialOutputPath   string
	ResultsName        string
	TmpResultsDir      string
	UnpackedResultsDir string
	VMTimeout          bool
}

func (sharder *ShardScheduler) Dump(filename string) {
	mock := JsonSharder{
		TestID:  sharder.testID,
		ProjID:  sharder.projID,
		OrigCmd: sharder.origCmd,

		Zone:           sharder.zone,
		Region:         sharder.region,
		GsBucket:       sharder.gsBucket,
		BucketSubdir:   sharder.bucketSubdir,
		GsKernel:       sharder.gsKernel,
		KernelVersion:  sharder.getKernelVersion(),
		ReportReceiver: sharder.reportReceiver,
		MaxShards:      sharder.maxShards,
		KeepDeadVM:     sharder.keepDeadVM,

		LogDir:  sharder.logDir,
		LogFile: sharder.logFile,
		AggDir:  sharder.aggDir,
		AggFile: sharder.aggFile,

		ValidArgs: sharder.validArgs,
		Configs:   sharder.configs,
	}
	for _, shard := range sharder.shards {
		mock.Shards = append(mock.Shards, shard.Dump())
	}

	file, _ := json.MarshalIndent(mock, "", "\t")
	ioutil.WriteFile(filename, file, 0644)
}

func (shard *ShardWorker) Dump() JsonShard {
	shard.mu.RLock()
	vmTimeout := shard.vmTimeout
	shard.mu.RUnlock()
	return JsonShard{
		ShardID:            shard.shardID,
		Name:               shard.name,
		Zone:               shard.zone,
		Config:             shard.config,
		Args:               shard.args,
		LogPath:            shard.logPath,
		CmdLogPath:         shard.cmdLogPath,
		SerialOutputPath:   shard.serialOutputPath,
		ResultsName:        shard.resultsName,
		UnpackedResultsDir: shard.unpackedResultsDir,
		VMTimeout:          vmTimeout,
	}
}

func (mock JsonShard) Read(sharder *ShardScheduler) *ShardWorker {
	shard := ShardWorker{
		sharder:            sharder,
		shardID:            mock.ShardID,
		name:               mock.Name,
		zone:               mock.Zone,
		config:             mock.Config,
		args:               mock.Args,
		logPath:            mock.LogPath,
		cmdLogPath:         mock.CmdLogPath,
		serialOutputPath:   mock.SerialOutputPath,
		resultsName:        mock.ResultsName,
		unpackedResultsDir: mock.UnpackedResultsDir,
		vmTimeout:          mock.VMTimeout,
	}
	return &shard
}

func ReadSharder(filename string) *ShardScheduler {
	file, _ := ioutil.ReadFile(filename)

	var mock JsonSharder
	json.Unmarshal(file, &mock)

	sharder := ShardScheduler{
		testID:  mock.TestID,
		projID:  mock.ProjID,
		origCmd: mock.OrigCmd,

		zone:           mock.Zone,
		region:         mock.Region,
		gsBucket:       mock.GsBucket,
		bucketSubdir:   mock.BucketSubdir,
		gsKernel:       mock.GsKernel,
		kernelVersion:  mock.KernelVersion,
		reportReceiver: mock.ReportReceiver,
		maxShards:      mock.MaxShards,
		keepDeadVM:     mock.KeepDeadVM,

		logDir:  mock.LogDir,
		logFile: mock.LogFile,
		aggDir:  mock.AggDir,
		aggFile: mock.AggFile,

		validArgs: mock.ValidArgs,
		configs:   mock.Configs,
	}

	sharder.gce, _ = gcp.NewService(sharder.gsBucket)
	for _, mockShard := range mock.Shards {
		sharder.shards = append(sharder.shards, mockShard.Read(&sharder))
	}
	return &sharder
}

func MockNewShardScheduler(c server.TaskRequest, testID string) (*ShardScheduler, error) {
	if err := check.ValidateTestID(testID); err != nil {
		return nil, fmt.Errorf("invalid testID: %w", err)
	}
	var maxShards int
	if c.Options != nil && c.Options.MaxShards != nil {
		if err := check.ValidateMaxShards(*c.Options.MaxShards); err != nil {
			return nil, fmt.Errorf("invalid max_shards: %w", err)
		}
		maxShards = *c.Options.MaxShards
	}
	sharder := ShardScheduler{
		testID:      testID,
		maxShards:   maxShards,
		testRequest: c,
		log:         logging.InitLogger("").WithField("testID", testID),
	}
	if c.ExtraOptions != nil && c.ExtraOptions.Requester == server.KCSBisectStep {
		sharder.reportKCS = true
	}

	return &sharder, nil
}

func (sharder *ShardScheduler) MockRun() {
	sharder.log.Warn("mock test finished")
	if sharder.testRequest.ExtraOptions != nil {
		sharder.log.WithField("result", sharder.testRequest.ExtraOptions.TestResult).Warn("get test results")
	}
	if sharder.reportKCS {
		parentID, _, ok := splitParentTestID(sharder.testID)
		if !ok {
			sharder.log.WithField("testID", sharder.testID).Error("Cannot extract parent bisect testID in mock run")
			return
		}
		req := sharder.testRequest
		var extraCopy server.InternalOptions
		if req.ExtraOptions != nil {
			extraCopy = *req.ExtraOptions
		}
		extraCopy.TestID = parentID
		extraCopy.Requester = server.LTMBisectStep
		req.ExtraOptions = &extraCopy
		if err := forwardKCSFunc(req, sharder.testID); err != nil {
			sharder.log.WithError(err).Error("Failed to forward mock bisect result to KCS")
		}
	}
}
