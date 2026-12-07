package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"thunk.org/gce-server/util/server"

	"github.com/sirupsen/logrus"
	"google.golang.org/api/compute/v1"
)

type fakeLTMShutdownGCE struct {
	mu               sync.Mutex
	info             *compute.Instance
	metadataCalls    []*compute.Metadata
	autoDeleteCalls  []string
	autoDeleteValues []bool
	deleteCalls      int
	deleteErrs       []error
}

func (f *fakeLTMShutdownGCE) GetInstanceInfo(string, string, string) (*compute.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.info, nil
}

func (f *fakeLTMShutdownGCE) SetMetadata(_ string, _ string, _ string, metadata *compute.Metadata) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metadataCalls = append(f.metadataCalls, metadata)
	return nil
}

func (f *fakeLTMShutdownGCE) SetDiskAutoDelete(_ string, _ string, _ string, deviceName string, autoDelete bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.autoDeleteCalls = append(f.autoDeleteCalls, deviceName)
	f.autoDeleteValues = append(f.autoDeleteValues, autoDelete)
	return nil
}

func (f *fakeLTMShutdownGCE) DeleteInstance(string, string, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	if len(f.deleteErrs) > 0 {
		err := f.deleteErrs[0]
		f.deleteErrs = f.deleteErrs[1:]
		return err
	}
	return nil
}

func (f *fakeLTMShutdownGCE) Close() {}

func resetLTMShutdownGlobals(t *testing.T) {
	t.Helper()

	origPoll := ltmDrainPollInterval
	origQueryTimeout := ltmKCSQueryTimeout
	origShutdownTimeout := ltmKCSShutdownTimeout
	origMetaDelay := ltmMetadataSettleDelay
	origDeleteRetry := ltmDeleteRetryInterval
	origMaxDelete := ltmMaxDeleteAttempts
	origQueryFunc := queryKCSStatusFunc
	origSendKCS := sendKCSShutdownFunc
	origShutdownVM := ltmShutdownVMFunc
	origNewGCE := newLTMShutdownGCE
	origProjZone := getLTMProjectZone
	origNewSharder := newShardScheduler
	origRunSharder := runShardScheduler
	origForwardKCS := forwardKCS

	ltmAdmissionMu.Lock()
	origLifecycle := ltmLifecycle
	origDeleting := ltmDeleting
	origHandlers := ltmInFlightHandlers
	origForwards := ltmInFlightForwards
	origGen := ltmWorkGen
	ltmLifecycle = server.NewLifecycle()
	ltmDeleting = false
	ltmInFlightHandlers = 0
	ltmInFlightForwards = 0
	ltmWorkGen = 0
	ltmAdmissionMu.Unlock()

	watcherLock.Lock()
	origWatchers := watcherMap
	origPendingW := pendingWatchers
	watcherMap = make(map[string]*GitWatcher)
	pendingWatchers = make(map[string]bool)
	watcherLock.Unlock()

	sharderLock.Lock()
	origSharders := sharderMap
	origPendingS := pendingSharders
	sharderMap = make(map[string]*ShardScheduler)
	pendingSharders = make(map[string]bool)
	sharderLock.Unlock()

	t.Cleanup(func() {
		ltmDrainPollInterval = origPoll
		ltmKCSQueryTimeout = origQueryTimeout
		ltmKCSShutdownTimeout = origShutdownTimeout
		ltmMetadataSettleDelay = origMetaDelay
		ltmDeleteRetryInterval = origDeleteRetry
		ltmMaxDeleteAttempts = origMaxDelete
		queryKCSStatusFunc = origQueryFunc
		sendKCSShutdownFunc = origSendKCS
		ltmShutdownVMFunc = origShutdownVM
		newLTMShutdownGCE = origNewGCE
		getLTMProjectZone = origProjZone
		newShardScheduler = origNewSharder
		runShardScheduler = origRunSharder
		forwardKCS = origForwardKCS

		ltmAdmissionMu.Lock()
		ltmLifecycle = origLifecycle
		ltmDeleting = origDeleting
		ltmInFlightHandlers = origHandlers
		ltmInFlightForwards = origForwards
		ltmWorkGen = origGen
		ltmAdmissionMu.Unlock()

		watcherLock.Lock()
		watcherMap = origWatchers
		pendingWatchers = origPendingW
		watcherLock.Unlock()

		sharderLock.Lock()
		sharderMap = origSharders
		pendingSharders = origPendingS
		sharderLock.Unlock()
	})
}

func TestLTMDrainStopsWatchersWaitsForWorkAndStableHandOff(t *testing.T) {
	resetLTMShutdownGlobals(t)

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	logEntry := logrus.NewEntry(logger)

	inst, err := server.New("127.0.0.1:0", "ltm-drain-test")
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	ltmAdmissionMu.Lock()
	ltmLifecycle = inst.Lifecycle()
	ltmAdmissionMu.Unlock()

	ltmDrainPollInterval = 20 * time.Millisecond

	// Register two watchers and one active sharder.
	w1 := &GitWatcher{testID: "w-alpha", done: make(chan struct{}), log: logEntry}
	w2 := &GitWatcher{testID: "w-beta", done: make(chan struct{}), log: logEntry}
	watcherLock.Lock()
	watcherMap[w1.testID] = w1
	watcherMap[w2.testID] = w2
	watcherLock.Unlock()

	s1 := &ShardScheduler{testID: "test-running-1", log: logEntry}
	sharderLock.Lock()
	sharderMap[s1.testID] = s1
	sharderLock.Unlock()

	// KCS initially reports 1 bisector, 1 active build, and active_tasks=1.
	var kcsMu sync.Mutex
	activeTasksVal := 1
	activeBuildsVal := 1
	kcsStatus := server.StatusResponse{
		Bisectors:    []server.BisectorInfo{{ID: "bisect-1"}},
		ActiveTasks:  &activeTasksVal,
		ActiveBuilds: &activeBuildsVal,
		Shutdown:     &server.ShutdownInfo{Mode: server.ShutdownDrain, Since: "2026-12-07T21:00:00Z"},
	}
	kcsRunning := true
	injectHandOffOnce := false
	handOffInjected := make(chan struct{})
	var queryCount atomic.Int32

	queryKCSStatusFunc = func(context.Context, *logrus.Entry) (server.StatusResponse, bool, error) {
		queryCount.Add(1)
		kcsMu.Lock()
		st := kcsStatus
		running := kcsRunning
		doInject := injectHandOffOnce
		injectHandOffOnce = false
		kcsMu.Unlock()
		if doInject {
			// Simulate a KCS -> LTM /internal hand-off occurring while LTM was
			// querying KCS: ltmWorkGen changes before KCS replies idle.
			noteLTMWorkChange()
			close(handOffInjected)
		}
		return st, running, nil
	}

	var kcsShutdownCalls []bool
	sendKCSShutdownFunc = func(_ context.Context, abort bool, _ *logrus.Entry) error {
		kcsShutdownCalls = append(kcsShutdownCalls, abort)
		return server.ErrShutdownUnsupported // verify old KCS does not block LTM VM delete
	}

	vmShutdownCh := make(chan string, 1)
	ltmShutdownVMFunc = func(_ *server.Instance, reason string) {
		vmShutdownCh <- reason
	}

	stopMgr := make(chan struct{})
	mgrFinished := make(chan struct{})
	go StartLTMShutdownManager(inst, stopMgr, mgrFinished)

	// Abort rejected with 400 in commit 5 without changing state.
	code, abortResp := handleLTMShutdown(logEntry, server.ShutdownRequest{Abort: true})
	if code != http.StatusBadRequest || abortResp.Status || ltmLifecycle.IsShuttingDown() {
		t.Fatalf("abort before impl: code=%d resp=%+v shuttingDown=%v", code, abortResp, ltmLifecycle.IsShuttingDown())
	}

	// Drain stops both watchers and reports waiting counts.
	code, resp := handleLTMShutdown(logEntry, server.ShutdownRequest{Abort: false})
	if code != http.StatusOK || !resp.Status || resp.Shutdown == nil || resp.Shutdown.Mode != server.ShutdownDrain {
		t.Fatalf("drain response = (%d, %+v)", code, resp)
	}
	if !strings.Contains(resp.Msg, "w-alpha, w-beta") || !strings.Contains(resp.Msg, "1 test") ||
		!strings.Contains(resp.Msg, "1 bisection") || !strings.Contains(resp.Msg, "1 build") {
		t.Fatalf("unexpected drain msg: %q", resp.Msg)
	}
	select {
	case <-w1.done:
	default:
		t.Fatal("expected w1.done to be closed")
	}
	select {
	case <-w2.done:
	default:
		t.Fatal("expected w2.done to be closed")
	}

	// Clean up stopped watchers (as watcher.Run's defer Clean would do).
	w1.Clean()
	w2.Clean()

	// /status includes LTM shutdown and KCS shutdown info.
	stRec := httptest.NewRecorder()
	status(stRec, httptest.NewRequest(http.MethodPost, "/status", nil), logEntry)
	var stResp server.StatusResponse
	if err := json.Unmarshal(stRec.Body.Bytes(), &stResp); err != nil {
		t.Fatal(err)
	}
	if stResp.Shutdown == nil || stResp.Shutdown.Mode != server.ShutdownDrain {
		t.Fatalf("/status missing LTM shutdown info: %+v", stResp.Shutdown)
	}
	if stResp.KCSShutdown == nil || stResp.KCSShutdown.Mode != server.ShutdownDrain {
		t.Fatalf("/status missing KCS shutdown info: %+v", stResp.KCSShutdown)
	}

	// User /gce-xfstests requests (including --unwatch) are rejected with 503.
	userBody, _ := json.Marshal(server.TaskRequest{
		CmdLine: base64.StdEncoding.EncodeToString([]byte("gce-xfstests ltm -c ext4/4k smoke")),
		Options: &server.UserOptions{UnWatch: "w-alpha"},
	})
	userRec := httptest.NewRecorder()
	runTests(userRec, httptest.NewRequest(http.MethodPost, "/gce-xfstests", bytes.NewReader(userBody)), logEntry, nil, false)
	if userRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("user request during drain = %d, want 503", userRec.Code)
	}

	// /internal KCSTest request IS admitted during drain.
	var admittedID string
	newShardScheduler = func(c server.TaskRequest, testID string) (*ShardScheduler, error) {
		admittedID = testID
		return &ShardScheduler{testID: testID, log: logEntry}, nil
	}
	runShardScheduler = func(*ShardScheduler) {}
	intBody, _ := json.Marshal(server.TaskRequest{
		RequestID: "kcs-cb-1",
		CmdLine:   base64.StdEncoding.EncodeToString([]byte("gce-xfstests ltm -c ext4/4k smoke")),
		Options:   &server.UserOptions{GsKernel: "gs://bkt/k.deb"},
		ExtraOptions: &server.InternalOptions{
			TestID:    "kcs-built-1",
			Requester: server.KCSTest,
			Password:  "test-password",
		},
	})
	intRec := httptest.NewRecorder()
	runTests(intRec, httptest.NewRequest(http.MethodPost, "/internal", bytes.NewReader(intBody)), logEntry, server.NewReplayCache(time.Hour, 16), true)
	if intRec.Code != http.StatusOK || admittedID != "kcs-built-1" {
		t.Fatalf("internal request during drain = (%d, %q), body=%s", intRec.Code, admittedID, intRec.Body.String())
	}

	// Drain must not complete while s1 is still active.
	select {
	case r := <-vmShutdownCh:
		t.Fatalf("shut down early while sharder active: %q", r)
	case <-time.After(80 * time.Millisecond):
	}

	// Finish s1; drain still waits because KCS reports active_tasks=1 and 1 bisector.
	sharderLock.Lock()
	delete(sharderMap, s1.testID)
	sharderLock.Unlock()
	noteLTMWorkChange()
	select {
	case r := <-vmShutdownCh:
		t.Fatalf("shut down early while KCS busy: %q", r)
	case <-time.After(80 * time.Millisecond):
	}

	// Now make KCS report idle, but inject a hand-off on the first idle query
	// so ltmWorkGen changes mid-query. Drain must reject that snapshot and
	// re-query before completing.
	kcsMu.Lock()
	zero := 0
	kcsStatus = server.StatusResponse{ActiveTasks: &zero, ActiveBuilds: &zero}
	injectHandOffOnce = true
	kcsMu.Unlock()
	ltmLifecycle.Notify()

	select {
	case <-handOffInjected:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for hand-off injection")
	}

	select {
	case reason := <-vmShutdownCh:
		if reason != "LTM shutdown requested" {
			t.Fatalf("vm shutdown reason = %q, want %q", reason, "LTM shutdown requested")
		}
	case <-time.After(2 * time.Second):
		close(stopMgr)
		t.Fatal("timed out waiting for LTM drain completion")
	}
	select {
	case <-mgrFinished:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for shutdown manager to exit")
	}
	if len(kcsShutdownCalls) != 1 || kcsShutdownCalls[0] {
		t.Fatalf("kcsShutdownCalls = %v, want [false]", kcsShutdownCalls)
	}
	if queryCount.Load() < 3 {
		t.Fatalf("expected re-query after hand-off race, total queries = %d", queryCount.Load())
	}
}

func TestLTMDrainWithOldKCSMissingActiveTasks(t *testing.T) {
	resetLTMShutdownGlobals(t)

	inst, err := server.New("127.0.0.1:0", "ltm-old-kcs-test")
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	ltmAdmissionMu.Lock()
	ltmLifecycle = inst.Lifecycle()
	ltmAdmissionMu.Unlock()

	ltmDrainPollInterval = 20 * time.Millisecond

	var kcsMu sync.Mutex
	kcsStatus := server.StatusResponse{
		Bisectors:   []server.BisectorInfo{{ID: "old-bisect"}},
		ActiveTasks: nil, // older KCS omits active_tasks
	}
	queryKCSStatusFunc = func(context.Context, *logrus.Entry) (server.StatusResponse, bool, error) {
		kcsMu.Lock()
		defer kcsMu.Unlock()
		return kcsStatus, true, nil
	}
	sendKCSShutdownFunc = func(context.Context, bool, *logrus.Entry) error { return nil }
	vmShutdownCh := make(chan struct{}, 1)
	ltmShutdownVMFunc = func(*server.Instance, string) { vmShutdownCh <- struct{}{} }

	stopMgr := make(chan struct{})
	mgrFinished := make(chan struct{})
	go StartLTMShutdownManager(inst, stopMgr, mgrFinished)

	requestLTMShutdown(false)
	select {
	case <-vmShutdownCh:
		t.Fatal("shut down while older KCS still reported an active bisector")
	case <-time.After(80 * time.Millisecond):
	}

	kcsMu.Lock()
	kcsStatus.Bisectors = nil
	kcsMu.Unlock()
	ltmLifecycle.Notify()

	select {
	case <-vmShutdownCh:
	case <-time.After(2 * time.Second):
		close(stopMgr)
		t.Fatal("timed out waiting for drain with older KCS")
	}
	<-mgrFinished
}

func TestLTMShutdownVMEnablesAutoDeleteAndRetries(t *testing.T) {
	resetLTMShutdownGlobals(t)

	ltmMetadataSettleDelay = 0
	ltmDeleteRetryInterval = 5 * time.Millisecond
	ltmMaxDeleteAttempts = 3
	getLTMProjectZone = func() (string, string, error) {
		return "test-proj", "us-central1-c", nil
	}

	fake := &fakeLTMShutdownGCE{
		info: &compute.Instance{
			Name:     server.LTMServer,
			Metadata: &compute.Metadata{},
			Disks: []*compute.AttachedDisk{
				{Boot: true, DeviceName: "xfstests-ltm", Type: "PERSISTENT", AutoDelete: false},
				{Boot: false, DeviceName: "local-ssd-0", Type: "SCRATCH", AutoDelete: false},
			},
		},
		deleteErrs: []error{errors.New("transient"), nil},
	}
	newLTMShutdownGCE = func() (ltmShutdownGCE, error) { return fake, nil }

	inst, err := server.New("127.0.0.1:0", "ltm-vm-test")
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	ltmShutdownVM(inst, "LTM shutdown requested")

	if len(fake.autoDeleteCalls) != 1 || fake.autoDeleteCalls[0] != "xfstests-ltm" || !fake.autoDeleteValues[0] {
		t.Fatalf("autoDelete calls = %v/%v, want [xfstests-ltm]/[true]", fake.autoDeleteCalls, fake.autoDeleteValues)
	}
	if fake.deleteCalls != 2 {
		t.Fatalf("deleteCalls = %d, want 2", fake.deleteCalls)
	}
	if len(fake.metadataCalls) != 1 || *fake.metadataCalls[0].Items[0].Value != "LTM shutdown requested" {
		t.Fatalf("unexpected metadata calls: %+v", fake.metadataCalls)
	}
}
