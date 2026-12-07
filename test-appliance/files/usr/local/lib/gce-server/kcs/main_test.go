package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"thunk.org/gce-server/util/server"

	"github.com/sirupsen/logrus"
)

type kcsFailingResponseWriter struct {
	header http.Header
	status int
}

func (f *kcsFailingResponseWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (f *kcsFailingResponseWriter) WriteHeader(code int) {
	f.status = code
}

func (f *kcsFailingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("simulated broken pipe")
}

func resetKCSMainGlobals(t *testing.T) {
	t.Helper()
	trackerMu.Lock()
	origShuttingDown := shuttingDown
	origActive := activeTasks
	origLifecycle := kcsLifecycle
	shuttingDown = false
	activeTasks = 0
	kcsLifecycle = server.NewLifecycle()
	trackerMu.Unlock()

	buildMapLock.Lock()
	origActiveBuilds := activeBuilds
	activeBuilds = make(map[string][32]byte)
	buildMapLock.Unlock()

	origStartBuild := startBuildFunc
	origRunBisect := runBisectFunc
	origGetTS := getTimeStamp

	t.Cleanup(func() {
		WaitTasks()
		startBuildFunc = origStartBuild
		runBisectFunc = origRunBisect
		getTimeStamp = origGetTS
		buildMapLock.Lock()
		activeBuilds = origActiveBuilds
		buildMapLock.Unlock()
		trackerMu.Lock()
		shuttingDown = origShuttingDown
		activeTasks = origActive
		kcsLifecycle = origLifecycle
		trackerMu.Unlock()
	})
}

func TestRunCompileInternalReplayShutdownAndIsolation(t *testing.T) {
	resetKCSMainGlobals(t)

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	logEntry := logrus.NewEntry(logger)

	var buildCount atomic.Int32
	var bisectCount atomic.Int32
	var capturedMu sync.Mutex
	var capturedBuildReq server.TaskRequest
	var capturedBisectReq server.TaskRequest
	buildCh := make(chan string, 8)
	bisectCh := make(chan string, 8)

	startBuildFunc = func(c server.TaskRequest, testID string, _ *logrus.Entry) {
		buildCount.Add(1)
		capturedMu.Lock()
		capturedBuildReq = c
		capturedMu.Unlock()
		buildCh <- testID
	}
	runBisectFunc = func(c server.TaskRequest, testID string, _ *logrus.Entry) {
		bisectCount.Add(1)
		capturedMu.Lock()
		capturedBisectReq = c
		capturedMu.Unlock()
		bisectCh <- testID
	}

	cache := server.NewReplayCache(time.Hour, 64)

	postCompile := func(t *testing.T, w http.ResponseWriter, tr server.TaskRequest, internal bool) {
		t.Helper()
		b, err := json.Marshal(tr)
		if err != nil {
			t.Fatal(err)
		}
		path := "/gce-xfstests"
		if internal {
			path = "/internal"
		}
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		runCompile(w, req, logEntry, cache, internal)
	}

	buildReq := server.TaskRequest{
		RequestID: "kcs-req-001",
		CmdLine:   base64.StdEncoding.EncodeToString([]byte("gce-xfstests ltm -c ext4/4k smoke")),
		Options: &server.UserOptions{
			CommitID: "HEAD",
			GitRepo:  "https://github.com/tytso/ext4.git",
		},
		ExtraOptions: &server.InternalOptions{
			TestID:    "20261206193500",
			Requester: server.LTMBuild,
			Password:  "test-password",
		},
	}

	// 1. Wrong password returns 403 without touching the replay cache.
	badAuth := buildReq
	badExtra := *buildReq.ExtraOptions
	badExtra.Password = "wrong"
	badAuth.ExtraOptions = &badExtra
	badRec := httptest.NewRecorder()
	postCompile(t, badRec, badAuth, true)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("bad password status = %d, want 403", badRec.Code)
	}
	if buildCount.Load() != 0 {
		t.Fatalf("buildCount = %d after 403, want 0", buildCount.Load())
	}

	// 2. 503 while shutting down is NOT cached: once KCS accepts tasks again,
	//    retrying the same request_id executes the build and returns 200 (not replayed).
	trackerMu.Lock()
	shuttingDown = true
	trackerMu.Unlock()
	sdRec := httptest.NewRecorder()
	postCompile(t, sdRec, buildReq, true)
	if sdRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("shutdown status = %d, want 503", sdRec.Code)
	}
	if buildCount.Load() != 0 {
		t.Fatalf("buildCount = %d during shutdown, want 0", buildCount.Load())
	}

	trackerMu.Lock()
	shuttingDown = false
	trackerMu.Unlock()

	// 3. First accepted call with a failing ResponseWriter commits before write,
	//    does not panic, clears RequestID, and retry replays 200 without rebuilding.
	fw := &kcsFailingResponseWriter{}
	postCompile(t, fw, buildReq, true)
	if fw.status != http.StatusOK {
		t.Fatalf("first call status = %d, want 200", fw.status)
	}
	select {
	case id := <-buildCh:
		if id != "20261206193500" {
			t.Fatalf("started build testID = %q, want 20261206193500", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StartBuild")
	}
	capturedMu.Lock()
	if capturedBuildReq.RequestID != "" {
		t.Fatalf("StartBuild TaskRequest retained RequestID %q, want empty", capturedBuildReq.RequestID)
	}
	capturedMu.Unlock()

	retryRec := httptest.NewRecorder()
	postCompile(t, retryRec, buildReq, true)
	if retryRec.Code != http.StatusOK {
		t.Fatalf("retry status = %d, want 200; body=%q", retryRec.Code, retryRec.Body.String())
	}
	var retryResp server.SimpleResponse
	if err := json.Unmarshal(retryRec.Body.Bytes(), &retryResp); err != nil {
		t.Fatal(err)
	}
	if !retryResp.Status || !retryResp.Replayed || retryResp.TestID != "20261206193500" {
		t.Fatalf("unexpected retry response: %+v", retryResp)
	}
	if buildCount.Load() != 1 {
		t.Fatalf("buildCount after replay = %d, want 1", buildCount.Load())
	}

	// 4. Conflicting payload with same request_id returns 409 Conflict.
	diffReq := buildReq
	diffOpts := *buildReq.Options
	diffOpts.CommitID = "v6.12"
	diffReq.Options = &diffOpts
	conflictRec := httptest.NewRecorder()
	postCompile(t, conflictRec, diffReq, true)
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409; body=%q", conflictRec.Code, conflictRec.Body.String())
	}

	// 5. Bisect internal request also clears RequestID before RunBisect.
	bisectReq := server.TaskRequest{
		RequestID: "kcs-bisect-001",
		CmdLine:   base64.StdEncoding.EncodeToString([]byte("gce-xfstests ltm -c ext4/4k smoke")),
		Options: &server.UserOptions{
			GoodCommit: "v6.11",
			BadCommit:  "v6.12",
			GitRepo:    "https://github.com/tytso/ext4.git",
		},
		ExtraOptions: &server.InternalOptions{
			TestID:    "20261206193501",
			Requester: server.LTMBisectStart,
			Password:  "test-password",
		},
	}
	bisectRec := httptest.NewRecorder()
	postCompile(t, bisectRec, bisectReq, true)
	if bisectRec.Code != http.StatusOK {
		t.Fatalf("bisect status = %d, want 200", bisectRec.Code)
	}
	select {
	case <-bisectCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RunBisect")
	}
	capturedMu.Lock()
	if capturedBisectReq.RequestID != "" {
		t.Fatalf("RunBisect TaskRequest retained RequestID %q, want empty", capturedBisectReq.RequestID)
	}
	capturedMu.Unlock()

	// 6. External /gce-xfstests requests are never tracked by the replay cache.
	seq := []string{"20261206193600", "20261206193601"}
	idx := 0
	getTimeStamp = func() string {
		id := seq[idx]
		idx++
		return id
	}
	extReq := server.TaskRequest{
		RequestID: "ext-kcs-ignored",
		CmdLine:   base64.StdEncoding.EncodeToString([]byte("gce-xfstests kcs --commit HEAD")),
		Options: &server.UserOptions{
			CommitID: "HEAD",
			GitRepo:  "https://github.com/tytso/ext4.git",
		},
	}
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		postCompile(t, rec, extReq, false)
		if rec.Code != http.StatusOK {
			t.Fatalf("external call %d status = %d, want 200", i+1, rec.Code)
		}
		var resp server.SimpleResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Replayed {
			t.Fatalf("external call %d unexpectedly returned Replayed=true", i+1)
		}
		select {
		case <-buildCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for external StartBuild")
		}
	}
	if buildCount.Load() != 3 {
		t.Fatalf("total buildCount = %d, want 3 (1 internal + 2 external)", buildCount.Load())
	}
}

func TestActiveBuildsCoalescingConflictReleaseAndUserRedraw(t *testing.T) {
	resetKCSMainGlobals(t)

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	logEntry := logrus.NewEntry(logger)

	// Concurrent reserveBuild race check.
	var reservedCount, dupCount atomic.Int32
	var wg sync.WaitGroup
	d := [32]byte{1, 2, 3}
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch reserveBuild("race-id", d) {
			case buildReserved:
				reservedCount.Add(1)
			case buildDuplicate:
				dupCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if reservedCount.Load() != 1 || dupCount.Load() != 15 {
		t.Fatalf("reserved=%d dup=%d, want 1 and 15", reservedCount.Load(), dupCount.Load())
	}
	releaseBuild("race-id")

	var buildCount atomic.Int32
	buildStarted := make(chan string, 4)
	releaseFirstBuild := make(chan struct{})

	startBuildFunc = func(_ server.TaskRequest, testID string, _ *logrus.Entry) {
		n := buildCount.Add(1)
		buildStarted <- testID
		if n == 1 {
			<-releaseFirstBuild
		}
	}

	postCompile := func(t *testing.T, tr server.TaskRequest, internal bool) (*httptest.ResponseRecorder, server.SimpleResponse) {
		t.Helper()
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
		runCompile(rec, req, logEntry, nil, internal)
		var resp server.SimpleResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to decode JSON %q: %v", rec.Body.String(), err)
		}
		return rec, resp
	}

	req1 := server.TaskRequest{
		CmdLine: base64.StdEncoding.EncodeToString([]byte("gce-xfstests ltm -c ext4/4k smoke")),
		Options: &server.UserOptions{
			CommitID: "HEAD",
			GitRepo:  "https://github.com/tytso/ext4.git",
		},
		ExtraOptions: &server.InternalOptions{
			TestID:    "20261206194000",
			Requester: server.LTMBuild,
			Password:  "test-password",
		},
	}

	// 1. Shutdown rejection (TryBeginTask() == false) does not leak activeBuilds reservation.
	trackerMu.Lock()
	shuttingDown = true
	trackerMu.Unlock()
	rec503, _ := postCompile(t, req1, true)
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec503.Code)
	}
	buildMapLock.Lock()
	_, leaked := activeBuilds["20261206194000"]
	buildMapLock.Unlock()
	if leaked {
		t.Fatal("503 shutdown rejection leaked activeBuilds reservation")
	}
	trackerMu.Lock()
	shuttingDown = false
	trackerMu.Unlock()

	// 2. Start first LTMBuild; hold it in flight.
	rec1, resp1 := postCompile(t, req1, true)
	if rec1.Code != http.StatusOK || !resp1.Status || resp1.TestID != "20261206194000" {
		t.Fatalf("first build = (%d, %+v), want 200", rec1.Code, resp1)
	}
	select {
	case <-buildStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first StartBuild")
	}

	// 3. Identical in-flight duplicate (no replay cache / distinct request_id) returns 200
	//    and does not start a second build.
	dupReq := req1
	dupReq.RequestID = "distinct-req-id"
	recDup, respDup := postCompile(t, dupReq, true)
	if recDup.Code != http.StatusOK || !respDup.Status {
		t.Fatalf("duplicate build = (%d, %+v), want 200 status=true", recDup.Code, respDup)
	}
	if respDup.TestID != "20261206194000" || respDup.Msg != "Kernel build already in progress" {
		t.Fatalf("unexpected coalesced response: %+v", respDup)
	}
	if buildCount.Load() != 1 {
		t.Fatalf("buildCount = %d after coalesced duplicate, want 1", buildCount.Load())
	}

	// 4. Differing payload for the same in-flight testID is rejected with 400.
	conflictReq := req1
	conflictOpts := *req1.Options
	conflictOpts.CommitID = "v6.12"
	conflictReq.Options = &conflictOpts
	recConf, respConf := postCompile(t, conflictReq, true)
	if recConf.Code != http.StatusBadRequest || respConf.Status {
		t.Fatalf("conflicting build = (%d, %+v), want 400 status=false", recConf.Code, respConf)
	}
	if respConf.Msg != "testID 20261206194000 is already building a different request" {
		t.Fatalf("unexpected conflict msg: %q", respConf.Msg)
	}
	if buildCount.Load() != 1 {
		t.Fatalf("buildCount = %d after conflict, want 1", buildCount.Load())
	}

	// 5. User-path build colliding with an in-flight LTMBuild UTC timestamp redraws testID.
	seq := []string{"20261206194000", "20261206194001"}
	idx := 0
	getTimeStamp = func() string {
		id := seq[idx]
		idx++
		return id
	}
	userReq := server.TaskRequest{
		CmdLine: base64.StdEncoding.EncodeToString([]byte("gce-xfstests kcs --commit HEAD")),
		Options: &server.UserOptions{
			CommitID: "HEAD",
			GitRepo:  "https://github.com/tytso/ext4.git",
		},
	}
	recUser, respUser := postCompile(t, userReq, false)
	if recUser.Code != http.StatusOK || !respUser.Status {
		t.Fatalf("user build = (%d, %+v), want 200", recUser.Code, respUser)
	}
	if respUser.TestID != "20261206194001" {
		t.Fatalf("user build TestID = %q, want redrawn 20261206194001", respUser.TestID)
	}
	select {
	case id := <-buildStarted:
		if id != "20261206194001" {
			t.Fatalf("user StartBuild testID = %q, want 20261206194001", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for user StartBuild")
	}

	// 6. Release the first build; once finished, activeBuilds reservation is cleared
	//    and a new build with the same testID starts normally.
	close(releaseFirstBuild)
	WaitTasks()

	recAgain, respAgain := postCompile(t, req1, true)
	if recAgain.Code != http.StatusOK || !respAgain.Status || respAgain.Msg != "Building kernel for LTM" {
		t.Fatalf("post-completion build = (%d, %+v), want 200 Building kernel for LTM", recAgain.Code, respAgain)
	}
	select {
	case id := <-buildStarted:
		if id != "20261206194000" {
			t.Fatalf("post-completion StartBuild testID = %q, want 20261206194000", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for post-completion StartBuild")
	}
	WaitTasks()
	if buildCount.Load() != 3 {
		t.Fatalf("final buildCount = %d, want 3", buildCount.Load())
	}
}
