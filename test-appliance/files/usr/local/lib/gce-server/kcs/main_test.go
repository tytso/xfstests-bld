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
	shuttingDown = false
	activeTasks = 0
	trackerMu.Unlock()

	origStartBuild := startBuildFunc
	origRunBisect := runBisectFunc
	origGetTS := getTimeStamp

	t.Cleanup(func() {
		WaitTasks()
		startBuildFunc = origStartBuild
		runBisectFunc = origRunBisect
		getTimeStamp = origGetTS
		trackerMu.Lock()
		shuttingDown = origShuttingDown
		activeTasks = origActive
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
