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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"thunk.org/gce-server/util/check"
	"thunk.org/gce-server/util/server"

	"github.com/sirupsen/logrus"
	"google.golang.org/api/compute/v1"
)

type fakeKCSShutdownGCE struct {
	mu                 sync.Mutex
	info               *compute.Instance
	getErr             error
	setMetaErr         error
	setAutoDeleteErr   error
	deleteErrs         []error
	metadataCalls      []*compute.Metadata
	autoDeleteCalls    []string
	autoDeleteValues   []bool
	deleteCalls        int
	events             []string
}

func (f *fakeKCSShutdownGCE) GetInstanceInfo(string, string, string) (*compute.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "get")
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.info, nil
}

func (f *fakeKCSShutdownGCE) SetMetadata(_ string, _ string, _ string, metadata *compute.Metadata) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "setMetadata")
	f.metadataCalls = append(f.metadataCalls, metadata)
	return f.setMetaErr
}

func (f *fakeKCSShutdownGCE) SetDiskAutoDelete(_ string, _ string, _ string, deviceName string, autoDelete bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "setDiskAutoDelete")
	f.autoDeleteCalls = append(f.autoDeleteCalls, deviceName)
	f.autoDeleteValues = append(f.autoDeleteValues, autoDelete)
	if f.setAutoDeleteErr != nil {
		return f.setAutoDeleteErr
	}
	if f.info != nil {
		for _, d := range f.info.Disks {
			if d.DeviceName == deviceName {
				d.AutoDelete = autoDelete
			}
		}
	}
	return nil
}

func (f *fakeKCSShutdownGCE) DeleteInstance(string, string, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "deleteInstance")
	f.deleteCalls++
	if len(f.deleteErrs) > 0 {
		err := f.deleteErrs[0]
		f.deleteErrs = f.deleteErrs[1:]
		return err
	}
	return nil
}

func (f *fakeKCSShutdownGCE) Close() {}

func resetKCSShutdownGlobals(t *testing.T) {
	t.Helper()
	resetKCSMainGlobals(t)
	resetBisectorGlobals(t)

	origTimeout := buildTimeout
	origDrainPoll := drainPollInterval
	origShutdown := shutdownFunc
	origMetaDelay := kcsMetadataSettleDelay
	origDeleteRetry := kcsDeleteRetryInterval
	origMaxDelete := kcsMaxDeleteAttempts
	origNewGCE := newKCSShutdownGCE
	origProjZone := getKCSProjectZone
	origSaveLog := saveLogFunc
	origUnmount := syncAndUnmountCacheFunc
	origTermCmds := terminateCommandsFunc
	origSendEmail := sendEmailFunc
	origSendInternal := sendInternalRequestKCS
	origAbortGrace := kcsAbortCommandGrace
	origAbortWait := kcsAbortWaitTimeout
	check.ResetAborted()

	t.Cleanup(func() {
		buildTimeout = origTimeout
		drainPollInterval = origDrainPoll
		shutdownFunc = origShutdown
		kcsMetadataSettleDelay = origMetaDelay
		kcsDeleteRetryInterval = origDeleteRetry
		kcsMaxDeleteAttempts = origMaxDelete
		newKCSShutdownGCE = origNewGCE
		getKCSProjectZone = origProjZone
		saveLogFunc = origSaveLog
		syncAndUnmountCacheFunc = origUnmount
		terminateCommandsFunc = origTermCmds
		sendEmailFunc = origSendEmail
		sendInternalRequestKCS = origSendInternal
		kcsAbortCommandGrace = origAbortGrace
		kcsAbortWaitTimeout = origAbortWait
		check.ResetAborted()
		select {
		case <-newBuild:
		default:
		}
	})
}

func TestKCSDrainWaitsForTaskAndBisectorAndAdmitsBisectStep(t *testing.T) {
	resetKCSShutdownGlobals(t)

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	logEntry := logrus.NewEntry(logger)

	inst, err := server.New("127.0.0.1:0", "kcs-drain-test")
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	defer inst.Close()
	kcsLifecycle = inst.Lifecycle()

	buildTimeout = 1 * time.Hour
	drainPollInterval = 20 * time.Millisecond

	shutdownCh := make(chan string, 1)
	shutdownFunc = func(_ *server.Instance, reason string) {
		shutdownCh <- reason
	}

	buildStarted := make(chan struct{})
	buildRelease := make(chan struct{})
	startBuildFunc = func(c server.TaskRequest, testID string, _ *logrus.Entry) {
		close(buildStarted)
		<-buildRelease
	}
	bisectStepRan := make(chan string, 2)
	runBisectFunc = func(c server.TaskRequest, testID string, _ *logrus.Entry) {
		bisectStepRan <- testID
	}

	cache := server.NewReplayCache(time.Hour, 64)
	postCompile := func(tr server.TaskRequest, internal bool) *httptest.ResponseRecorder {
		b, err := json.Marshal(tr)
		if err != nil {
			t.Fatal(err)
		}
		path := "/gce-xfstests"
		if internal {
			path = "/internal"
		}
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		rec := httptest.NewRecorder()
		runCompile(rec, req, logEntry, cache, internal)
		return rec
	}

	// Start an LTMBuild and register an existing bisector.
	inFlightBuild := server.TaskRequest{
		RequestID: "req-inflight-build",
		CmdLine:   base64.StdEncoding.EncodeToString([]byte("gce-xfstests ltm -c ext4/4k smoke")),
		Options:   &server.UserOptions{CommitID: "HEAD", GitRepo: "https://github.com/tytso/ext4.git"},
		ExtraOptions: &server.InternalOptions{
			TestID:    "build-1",
			Requester: server.LTMBuild,
			Password:  "test-password",
		},
	}
	if rec := postCompile(inFlightBuild, true); rec.Code != http.StatusOK {
		t.Fatalf("initial build status = %d, body=%s", rec.Code, rec.Body.String())
	}
	<-buildStarted

	bisector := &GitBisector{
		testID:     "bisect-1",
		done:       make(chan struct{}),
		lastActive: time.Now(),
	}
	bisectorLock.Lock()
	bisectorMap["bisect-1"] = bisector
	bisectorLock.Unlock()

	stop := make(chan struct{})
	finished := make(chan struct{})
	go StartTracker(inst, stop, finished)

	// Request drain shutdown.
	code, resp := handleKCSShutdown(server.ShutdownRequest{Abort: false})
	if code != http.StatusOK || !resp.Status || resp.Shutdown == nil || resp.Shutdown.Mode != server.ShutdownDrain {
		t.Fatalf("drain response: code=%d resp=%+v", code, resp)
	}
	if resp.Shutdown.Waiting == nil || resp.Shutdown.Waiting.Builds != 1 || resp.Shutdown.Waiting.Bisections != 1 {
		t.Fatalf("unexpected waiting counts: %+v", resp.Shutdown.Waiting)
	}
	if !strings.Contains(resp.Msg, "1 build") || !strings.Contains(resp.Msg, "1 bisection") {
		t.Fatalf("unexpected drain message: %q", resp.Msg)
	}

	// /internal-status reports active_tasks and shutdown info.
	statusBody, _ := json.Marshal(server.TaskRequest{
		ExtraOptions: &server.InternalOptions{Requester: server.Query, Password: "test-password"},
	})
	statusRec := httptest.NewRecorder()
	status(statusRec, httptest.NewRequest(http.MethodPost, "/internal-status", bytes.NewReader(statusBody)), logEntry)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("/internal-status code = %d, body=%s", statusRec.Code, statusRec.Body.String())
	}
	var st server.StatusResponse
	if err := json.Unmarshal(statusRec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.ActiveTasks == nil || *st.ActiveTasks != 1 {
		t.Fatalf("status ActiveTasks = %v, want 1", st.ActiveTasks)
	}
	if st.Shutdown == nil || st.Shutdown.Mode != server.ShutdownDrain {
		t.Fatalf("status Shutdown = %+v, want drain", st.Shutdown)
	}

	// New user build, new LTMBuild, and new LTMBisectStart are rejected with 503.
	newUserReq := server.TaskRequest{
		CmdLine: base64.StdEncoding.EncodeToString([]byte("gce-xfstests kcs --commit HEAD")),
		Options: &server.UserOptions{CommitID: "HEAD", GitRepo: "https://github.com/tytso/ext4.git"},
	}
	if rec := postCompile(newUserReq, false); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("new user build during drain: status = %d, want 503", rec.Code)
	}
	newLTMBuild := inFlightBuild
	newLTMBuild.RequestID = "req-new-build"
	extra2 := *inFlightBuild.ExtraOptions
	extra2.TestID = "build-2"
	newLTMBuild.ExtraOptions = &extra2
	if rec := postCompile(newLTMBuild, true); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("new LTMBuild during drain: status = %d, want 503", rec.Code)
	}
	newBisectStart := server.TaskRequest{
		RequestID: "req-new-bisect",
		CmdLine:   base64.StdEncoding.EncodeToString([]byte("gce-xfstests ltm -c ext4/4k smoke")),
		Options:   &server.UserOptions{BadCommit: "HEAD", GoodCommit: "HEAD~1", GitRepo: "https://github.com/tytso/ext4.git"},
		ExtraOptions: &server.InternalOptions{
			TestID:    "bisect-new",
			Requester: server.LTMBisectStart,
			Password:  "test-password",
		},
	}
	if rec := postCompile(newBisectStart, true); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("new LTMBisectStart during drain: status = %d, want 503", rec.Code)
	}

	// Continuing LTMBisectStep IS admitted during drain.
	bisectStep := server.TaskRequest{
		RequestID: "req-bisect-step",
		CmdLine:   base64.StdEncoding.EncodeToString([]byte("gce-xfstests ltm -c ext4/4k smoke")),
		Options:   &server.UserOptions{CommitID: "abc123", GitRepo: "https://github.com/tytso/ext4.git"},
		ExtraOptions: &server.InternalOptions{
			TestID:     "bisect-1",
			Requester:  server.LTMBisectStep,
			TestResult: server.Pass,
			Password:   "test-password",
		},
	}
	if rec := postCompile(bisectStep, true); rec.Code != http.StatusOK {
		t.Fatalf("LTMBisectStep during drain: status = %d, body=%s", rec.Code, rec.Body.String())
	}
	select {
	case id := <-bisectStepRan:
		if id != "bisect-1" {
			t.Fatalf("bisect step ran for %q, want bisect-1", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for admitted LTMBisectStep")
	}

	// Drain must not complete while the build is still running.
	select {
	case r := <-shutdownCh:
		t.Fatalf("shut down early while build active: %q", r)
	case <-time.After(100 * time.Millisecond):
	}

	// Release the build; drain must still wait for the active bisector.
	close(buildRelease)
	WaitTasks()
	select {
	case r := <-shutdownCh:
		t.Fatalf("shut down early while bisector active: %q", r)
	case <-time.After(100 * time.Millisecond):
	}

	// Clean up the bisector; StartTracker must wake and shut down immediately.
	bisector.Clean()
	select {
	case reason := <-shutdownCh:
		if reason != "KCS shutdown requested" {
			t.Fatalf("drain shutdown reason = %q, want %q", reason, "KCS shutdown requested")
		}
	case <-time.After(2 * time.Second):
		close(stop)
		t.Fatal("timed out waiting for KCS drain shutdown after bisector finished")
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StartTracker to exit")
	}
}

func TestShutdownWithReasonCacheDiskPreservation(t *testing.T) {
	resetKCSShutdownGlobals(t)

	kcsMetadataSettleDelay = 0
	kcsDeleteRetryInterval = 5 * time.Millisecond
	kcsMaxDeleteAttempts = 3
	getKCSProjectZone = func() (string, string, error) {
		return "test-proj", "us-central1-c", nil
	}

	t.Run("autoDelete already false deletes VM directly", func(t *testing.T) {
		fake := &fakeKCSShutdownGCE{
			info: &compute.Instance{
				Name:     server.KCSServer,
				Metadata: &compute.Metadata{},
				Disks: []*compute.AttachedDisk{
					{Boot: true, DeviceName: "boot", AutoDelete: true},
					{Boot: false, DeviceName: "kcs-cache", Source: "zones/us-central1-c/disks/kcs-cache-disk", AutoDelete: false},
				},
			},
		}
		var saved, unmounted bool
		newKCSShutdownGCE = func() (kcsShutdownGCE, error) { return fake, nil }
		saveLogFunc = func(*logrus.Entry) { saved = true }
		syncAndUnmountCacheFunc = func(*logrus.Entry) { unmounted = true }

		inst, err := server.New("127.0.0.1:0", "kcs-test")
		if err != nil {
			t.Fatal(err)
		}
		defer inst.Close()

		shutdownWithReason(inst, "KCS shutdown requested")
		if !saved || !unmounted {
			t.Fatalf("expected saveLog and unmount to run: saved=%v unmounted=%v", saved, unmounted)
		}
		if len(fake.autoDeleteCalls) != 0 {
			t.Fatalf("unexpected SetDiskAutoDelete calls: %v", fake.autoDeleteCalls)
		}
		if fake.deleteCalls != 1 {
			t.Fatalf("deleteCalls = %d, want 1", fake.deleteCalls)
		}
		if len(fake.metadataCalls) != 1 || len(fake.metadataCalls[0].Items) != 1 ||
			*fake.metadataCalls[0].Items[0].Value != "KCS shutdown requested" {
			t.Fatalf("unexpected metadata calls: %+v", fake.metadataCalls)
		}
	})

	t.Run("autoDelete true is disabled before DeleteInstance", func(t *testing.T) {
		fake := &fakeKCSShutdownGCE{
			info: &compute.Instance{
				Name:     server.KCSServer,
				Metadata: &compute.Metadata{},
				Disks: []*compute.AttachedDisk{
					{Boot: true, DeviceName: "boot", AutoDelete: true},
					{Boot: false, DeviceName: "kcs-cache", Source: "zones/us-central1-c/disks/kcs-cache-disk", AutoDelete: true},
				},
			},
		}
		newKCSShutdownGCE = func() (kcsShutdownGCE, error) { return fake, nil }
		saveLogFunc = func(*logrus.Entry) {}
		syncAndUnmountCacheFunc = func(*logrus.Entry) {}

		inst, err := server.New("127.0.0.1:0", "kcs-test")
		if err != nil {
			t.Fatal(err)
		}
		defer inst.Close()

		shutdownWithReason(inst, "KCS shutdown requested")
		if len(fake.autoDeleteCalls) != 1 || fake.autoDeleteCalls[0] != "kcs-cache" || fake.autoDeleteValues[0] {
			t.Fatalf("autoDelete calls = %v/%v, want [kcs-cache]/[false]", fake.autoDeleteCalls, fake.autoDeleteValues)
		}
		if fake.deleteCalls != 1 {
			t.Fatalf("deleteCalls = %d, want 1", fake.deleteCalls)
		}
		// Verify SetDiskAutoDelete ran before DeleteInstance.
		wantOrder := []string{"get", "setMetadata", "get", "setDiskAutoDelete", "deleteInstance"}
		if strings.Join(fake.events, ",") != strings.Join(wantOrder, ",") {
			t.Fatalf("event order = %v, want %v", fake.events, wantOrder)
		}
	})

	t.Run("SetDiskAutoDelete error blocks VM deletion", func(t *testing.T) {
		fake := &fakeKCSShutdownGCE{
			info: &compute.Instance{
				Name:     server.KCSServer,
				Metadata: &compute.Metadata{},
				Disks: []*compute.AttachedDisk{
					{Boot: true, DeviceName: "boot", AutoDelete: true},
					{Boot: false, DeviceName: "kcs-cache", Source: "zones/us-central1-c/disks/kcs-cache-disk", AutoDelete: true},
				},
			},
			setAutoDeleteErr: errors.New("permission denied"),
		}
		newKCSShutdownGCE = func() (kcsShutdownGCE, error) { return fake, nil }
		saveLogFunc = func(*logrus.Entry) {}
		syncAndUnmountCacheFunc = func(*logrus.Entry) {}

		inst, err := server.New("127.0.0.1:0", "kcs-test")
		if err != nil {
			t.Fatal(err)
		}
		defer inst.Close()

		shutdownWithReason(inst, "KCS shutdown requested")
		if fake.deleteCalls != 0 {
			t.Fatalf("deleteCalls = %d, want 0 when cache disk auto-delete cannot be disabled", fake.deleteCalls)
		}
	})

	t.Run("DeleteInstance retries transient failure", func(t *testing.T) {
		fake := &fakeKCSShutdownGCE{
			info: &compute.Instance{
				Name:     server.KCSServer,
				Metadata: &compute.Metadata{},
				Disks: []*compute.AttachedDisk{
					{Boot: false, DeviceName: "kcs-cache", AutoDelete: false},
				},
			},
			deleteErrs: []error{errors.New("transient 1"), nil},
		}
		newKCSShutdownGCE = func() (kcsShutdownGCE, error) { return fake, nil }
		saveLogFunc = func(*logrus.Entry) {}
		syncAndUnmountCacheFunc = func(*logrus.Entry) {}

		inst, err := server.New("127.0.0.1:0", "kcs-test")
		if err != nil {
			t.Fatal(err)
		}
		defer inst.Close()

		shutdownWithReason(inst, "KCS shutdown requested")
		if fake.deleteCalls != 2 {
			t.Fatalf("deleteCalls = %d, want 2", fake.deleteCalls)
		}
	})
}

type recordedEmail struct {
	subject   string
	body      string
	receivers string
}

func TestKCSAbortTerminatesCommandsCleansBisectorsAndSendsNotices(t *testing.T) {
	resetKCSShutdownGlobals(t)

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	logEntry := logrus.NewEntry(logger)

	inst, err := server.New("127.0.0.1:0", "kcs-abort-test")
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	kcsLifecycle = inst.Lifecycle()

	buildTimeout = 1 * time.Hour
	drainPollInterval = 20 * time.Millisecond
	kcsAbortCommandGrace = 100 * time.Millisecond
	kcsAbortWaitTimeout = 5 * time.Second

	var emailMu sync.Mutex
	var emails []recordedEmail
	sendEmailFunc = func(subject, content, receivers string) error {
		emailMu.Lock()
		emails = append(emails, recordedEmail{subject: subject, body: content, receivers: receivers})
		emailMu.Unlock()
		return nil
	}

	var ltmCallbacks atomic.Int32
	sendInternalRequestKCS = func(ctx context.Context, _ server.TaskRequest, _ *logrus.Entry, _ bool) error {
		ltmCallbacks.Add(1)
		return ctx.Err()
	}

	shutdownCh := make(chan string, 1)
	shutdownFunc = func(_ *server.Instance, reason string) {
		shutdownCh <- reason
	}

	// Simulate an active build running a long shell script via check.Run,
	// guarded by handleBuildAbort (just like StartBuild).
	tmp := t.TempDir()
	readyFile := filepath.Join(tmp, "running")
	if !TryBeginTaskKind(false) {
		t.Fatal("TryBeginTaskKind failed")
	}
	reserveBuild("build-abort-1", [32]byte{1})
	go func() {
		defer EndTask()
		defer releaseBuild("build-abort-1")
		defer handleBuildAbort(logEntry, "build-abort-1", "dev@example.com")

		cmd := exec.Command("bash", "-c", `touch "$1"; exec sleep 60`, "bash", readyFile)
		if err := check.Run(cmd, tmp, check.EmptyEnv, io.Discard, io.Discard); err != nil {
			if kcsLifecycle.IsAborting() || errors.Is(err, check.ErrAborted) {
				panic(errKCSAborted)
			}
			panic(err)
		}
		_ = sendInternalRequestKCS(kcsLifecycle.AbortContext(), server.TaskRequest{}, logEntry, false)
	}()

	// Wait until the child command is running.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatalf("fake build script never started: %v", err)
	}

	// Register an idle bisector waiting on LTM.
	idleBisector := &GitBisector{
		testID: "bisect-idle-1",
		testRequest: server.TaskRequest{
			Options: &server.UserOptions{
				ReportEmail:     "bisect@example.com",
				ReportFailEmail: "bisect-fail@example.com",
			},
		},
		done:       make(chan struct{}),
		lastActive: time.Now(),
	}
	bisectorLock.Lock()
	bisectorMap["bisect-idle-1"] = idleBisector
	bisectorLock.Unlock()

	stop := make(chan struct{})
	finished := make(chan struct{})
	go StartTracker(inst, stop, finished)

	// Start in drain mode first, then upgrade to abort.
	code, drainResp := handleKCSShutdown(server.ShutdownRequest{Abort: false})
	if code != http.StatusOK || drainResp.Shutdown.Mode != server.ShutdownDrain {
		t.Fatalf("drain response = (%d, %+v)", code, drainResp)
	}
	code, abortResp := handleKCSShutdown(server.ShutdownRequest{Abort: true})
	if code != http.StatusOK || !abortResp.Status || abortResp.Shutdown.Mode != server.ShutdownAbort {
		t.Fatalf("abort upgrade response = (%d, %+v)", code, abortResp)
	}

	// Continuing LTMBisectStep must now be rejected.
	if TryBeginTaskKind(true) {
		EndTask()
		t.Fatal("expected TryBeginTaskKind(true) to fail while aborting")
	}

	select {
	case reason := <-shutdownCh:
		if reason != "KCS shutdown aborted" {
			t.Fatalf("abort shutdown reason = %q, want %q", reason, "KCS shutdown aborted")
		}
	case <-time.After(5 * time.Second):
		close(stop)
		t.Fatal("timed out waiting for KCS abort shutdown")
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StartTracker to exit")
	}

	if HasActiveOrPendingBisectors() {
		t.Fatal("expected idle bisector to be cleaned up on abort")
	}
	if ltmCallbacks.Load() != 0 {
		t.Fatalf("expected 0 LTM callbacks on abort, got %d", ltmCallbacks.Load())
	}

	emailMu.Lock()
	gotEmails := append([]recordedEmail(nil), emails...)
	emailMu.Unlock()
	if len(gotEmails) != 2 {
		t.Fatalf("expected 2 abort notice emails (1 build + 1 bisect), got %d: %+v", len(gotEmails), gotEmails)
	}
	var sawBuild, sawBisect bool
	for _, m := range gotEmails {
		if strings.Contains(m.subject, "build-abort-1") && strings.Contains(m.subject, "aborted") && m.receivers == "dev@example.com" {
			sawBuild = true
		}
		if strings.Contains(m.subject, "bisect-idle-1") && strings.Contains(m.subject, "aborted") && m.receivers == "bisect-fail@example.com" {
			sawBisect = true
		}
	}
	if !sawBuild || !sawBisect {
		t.Fatalf("missing expected abort notice emails: %+v", gotEmails)
	}
}

func TestKCSBisectAbortDoesNotSkipCommit(t *testing.T) {
	resetKCSShutdownGlobals(t)

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	logEntry := logrus.NewEntry(logger)

	var emailMu sync.Mutex
	var emails []recordedEmail
	sendEmailFunc = func(subject, content, receivers string) error {
		emailMu.Lock()
		emails = append(emails, recordedEmail{subject: subject, body: content, receivers: receivers})
		emailMu.Unlock()
		return nil
	}

	// Put lifecycle into abort before RunBuild is called inside bisector.Build().
	kcsLifecycle.RequestShutdown(true)

	bisector := &GitBisector{
		testID: "bisect-build-abort",
		testRequest: server.TaskRequest{
			Options: &server.UserOptions{
				ReportFailEmail: "bisect@example.com",
			},
			ExtraOptions: &server.InternalOptions{
				TestID: "bisect-build-abort",
			},
		},
		done:       make(chan struct{}),
		lastActive: time.Now(),
		log:        logEntry,
	}
	bisectorLock.Lock()
	bisectorMap["bisect-build-abort"] = bisector
	bisectorLock.Unlock()

	// Exercise RunBuild's immediate abort exit and handleBisectAbort catching errKCSAborted.
	if err := RunBuild(nil, "bkt", "gs://bkt/k", "", "", "", "amd64", "bisect-build-abort-deadbeef", filepath.Join(t.TempDir(), "b.log")); !errors.Is(err, errKCSAborted) {
		t.Fatalf("RunBuild while aborting = %v, want errKCSAborted", err)
	}

	func() {
		defer handleBisectAbort(logEntry, "bisect-build-abort", &bisector, "bisect@example.com")
		defer bisector.Exit()
		panic(errKCSAborted)
	}()

	if HasActiveOrPendingBisectors() {
		t.Fatal("expected bisector to be cleaned up by abort handler")
	}

	// Calling abortRemainingBisectors afterwards must not send a second email.
	abortRemainingBisectors(logEntry)

	emailMu.Lock()
	gotEmails := append([]recordedEmail(nil), emails...)
	emailMu.Unlock()
	if len(gotEmails) != 1 || gotEmails[0].receivers != "bisect@example.com" {
		t.Fatalf("expected exactly 1 abort notice email, got %+v", gotEmails)
	}
}
