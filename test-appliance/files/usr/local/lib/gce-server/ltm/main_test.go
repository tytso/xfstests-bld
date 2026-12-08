package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"thunk.org/gce-server/util/parser"
	"thunk.org/gce-server/util/server"

	"github.com/sirupsen/logrus"
)

func setupLTMFakeXfsRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	for fs, cfgs := range map[string][]string{
		"ext4":  {"4k", "1k"},
		"btrfs": {"default"},
	} {
		cfgDir := filepath.Join(root, "fs", fs, "cfg")
		if err := os.MkdirAll(cfgDir, 0755); err != nil {
			t.Fatal(err)
		}
		for _, c := range cfgs {
			if err := os.WriteFile(filepath.Join(cfgDir, c), []byte("# cfg\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "all.list"), []byte(strings.Join(cfgs, "\n")+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	groupLists := map[string]string{
		"generic": "001 auto quick rw\n002 auto dangerous\n",
		"btrfs":   "001 auto quick balance\n",
	}
	for dir, content := range groupLists {
		d := filepath.Join(root, "xfstests", "tests", dir)
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "group.list"), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestRunTestsPreValidatesConfigsAndGroupsBeforeKCSAndWatcher(t *testing.T) {
	restoreXfs := parser.SetXfsPath(setupLTMFakeXfsRoot(t))
	defer restoreXfs()

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	logEntry := logrus.NewEntry(logger)

	calledCh := make(chan server.TaskRequest, 4)
	origForwardKCS := forwardKCS
	forwardKCS = func(req server.TaskRequest, testID string) error {
		calledCh <- req
		return nil
	}
	defer func() {
		forwardKCS = origForwardKCS
	}()

	postRunTests := func(t *testing.T, cmdLine string, opts server.UserOptions) (*httptest.ResponseRecorder, server.SimpleResponse) {
		t.Helper()
		body, err := json.Marshal(server.TaskRequest{
			CmdLine: base64.StdEncoding.EncodeToString([]byte(cmdLine)),
			Options: &opts,
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/gce-xfstests", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		runTests(rec, req, logEntry, nil, false)
		var resp server.SimpleResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to decode JSON response %q: %v", rec.Body.String(), err)
		}
		return rec, resp
	}

	rejectCases := []struct {
		name    string
		cmd     string
		opts    server.UserOptions
		wantMsg string
	}{
		{
			name:    "commit with typo group",
			cmd:     "gce-xfstests ltm -c ext4/4k -g quik --commit HEAD",
			opts:    server.UserOptions{CommitID: "HEAD", GitRepo: "https://github.com/tytso/ext4.git", TestRunID: "test-commit-typo"},
			wantMsg: `unknown test group "quik" (did you mean "quick"?)`,
		},
		{
			name:    "commit with per-fs empty group",
			cmd:     "gce-xfstests ltm -c ext4/4k -g balance --commit HEAD",
			opts:    server.UserOptions{CommitID: "HEAD", GitRepo: "https://github.com/tytso/ext4.git", TestRunID: "test-commit-empty"},
			wantMsg: `test group "balance" has no tests for ext4`,
		},
		{
			name:    "commit with unknown config",
			cmd:     "gce-xfstests ltm -c ext4/typo -g quick --commit HEAD",
			opts:    server.UserOptions{CommitID: "HEAD", GitRepo: "https://github.com/tytso/ext4.git", TestRunID: "test-commit-badcfg"},
			wantMsg: `unknown configuration ext4/typo`,
		},
		{
			name:    "watch with typo group",
			cmd:     "gce-xfstests ltm -c ext4/4k -g quik --watch main",
			opts:    server.UserOptions{BranchName: "main", GitRepo: "https://github.com/tytso/ext4.git", TestRunID: "test-watch-typo"},
			wantMsg: `unknown test group "quik"`,
		},
		{
			name:    "watch with unknown filesystem",
			cmd:     "gce-xfstests ltm -c zfs/4k -g quick --watch main",
			opts:    server.UserOptions{BranchName: "main", GitRepo: "https://github.com/tytso/ext4.git", TestRunID: "test-watch-badfs"},
			wantMsg: `unknown file system type "zfs"`,
		},
		{
			name: "bisect with typo exclude group",
			cmd:  "gce-xfstests ltm -c ext4/4k -g auto -x dangerus --bisect-good v6.11 --bisect-bad v6.12",
			opts: server.UserOptions{
				GoodCommit: "v6.11",
				BadCommit:  "v6.12",
				GitRepo:    "https://github.com/tytso/ext4.git",
				TestRunID:  "test-bisect-typo",
			},
			wantMsg: `unknown exclude group "dangerus" (did you mean "dangerous"?)`,
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			rec, resp := postRunTests(t, tc.cmd, tc.opts)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%q", rec.Code, rec.Body.String())
			}
			if resp.Status {
				t.Fatalf("resp.Status = true, want false")
			}
			if !strings.Contains(resp.Msg, tc.wantMsg) {
				t.Fatalf("resp.Msg = %q, want substring %q", resp.Msg, tc.wantMsg)
			}
			select {
			case req := <-calledCh:
				t.Fatalf("forwardKCS unexpectedly called with %+v", req)
			default:
			}
		})
	}

	// Valid --commit and --no-group-check requests pass pre-validation and reach KCS.
	validCases := []struct {
		name          string
		cmd           string
		opts          server.UserOptions
		wantRequester server.RequestType
	}{
		{
			name:          "valid commit request",
			cmd:           "gce-xfstests ltm -c ext4/4k -g quick --commit HEAD",
			opts:          server.UserOptions{CommitID: "HEAD", GitRepo: "https://github.com/tytso/ext4.git", TestRunID: "test-commit-ok"},
			wantRequester: server.LTMBuild,
		},
		{
			name:          "valid commit with --no-group-check",
			cmd:           "gce-xfstests ltm -c ext4/4k --no-group-check -g futuregrp --commit HEAD",
			opts:          server.UserOptions{CommitID: "HEAD", GitRepo: "https://github.com/tytso/ext4.git", TestRunID: "test-commit-nocheck"},
			wantRequester: server.LTMBuild,
		},
		{
			name: "valid bisect request with btrfs-only group",
			cmd:  "gce-xfstests ltm -c btrfs/default -g balance --bisect-good v6.11 --bisect-bad v6.12",
			opts: server.UserOptions{
				GoodCommit: "v6.11",
				BadCommit:  "v6.12",
				GitRepo:    "https://github.com/tytso/ext4.git",
				TestRunID:  "test-bisect-ok",
			},
			wantRequester: server.LTMBisectStart,
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			rec, resp := postRunTests(t, tc.cmd, tc.opts)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%q", rec.Code, rec.Body.String())
			}
			if !resp.Status {
				t.Fatalf("resp.Status = false, want true; msg=%q", resp.Msg)
			}
			select {
			case req := <-calledCh:
				if req.ExtraOptions == nil || req.ExtraOptions.Requester != tc.wantRequester {
					t.Fatalf("forwardKCS requester = %+v, want %v", req.ExtraOptions, tc.wantRequester)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for forwardKCS call")
			}
		})
	}
}

func TestAutoGeneratedTestIDSkipsInUseIDs(t *testing.T) {
	restoreXfs := parser.SetXfsPath(setupLTMFakeXfsRoot(t))
	defer restoreXfs()
	resetSharderGlobals(t)
	resetWatcherGlobals(t)

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	logEntry := logrus.NewEntry(logger)

	// Direct constructor checks: preserve exact messages while matching errTestIDInUse.
	sharderLock.Lock()
	sharderMap["direct-sharder-dup"] = &ShardScheduler{testID: "direct-sharder-dup"}
	sharderLock.Unlock()
	if _, err := NewShardScheduler(server.TaskRequest{Options: &server.UserOptions{}}, "direct-sharder-dup"); err == nil {
		t.Fatal("expected NewShardScheduler collision error")
	} else {
		if !errors.Is(err, errTestIDInUse) {
			t.Fatalf("NewShardScheduler error %v does not match errTestIDInUse", err)
		}
		if got, want := err.Error(), "testID direct-sharder-dup is already running"; got != want {
			t.Fatalf("NewShardScheduler error = %q, want %q", got, want)
		}
	}

	watcherLock.Lock()
	watcherMap["direct-watcher-dup"] = &GitWatcher{testID: "direct-watcher-dup"}
	watcherLock.Unlock()
	if _, err := NewGitWatcher(server.TaskRequest{Options: &server.UserOptions{}}, "direct-watcher-dup"); err == nil {
		t.Fatal("expected NewGitWatcher collision error")
	} else {
		if !errors.Is(err, errTestIDInUse) {
			t.Fatalf("NewGitWatcher error %v does not match errTestIDInUse", err)
		}
		if got, want := err.Error(), "given testID is already linked with a watcher"; got != want {
			t.Fatalf("NewGitWatcher error = %q, want %q", got, want)
		}
	}

	origGetTimeStamp := getTimeStamp
	origNewSharder := newShardScheduler
	origNewWatcher := newGitWatcher
	origRunSharder := runShardScheduler
	origRunWatcher := runGitWatcher
	t.Cleanup(func() {
		getTimeStamp = origGetTimeStamp
		newShardScheduler = origNewSharder
		newGitWatcher = origNewWatcher
		runShardScheduler = origRunSharder
		runGitWatcher = origRunWatcher
	})

	runShardScheduler = func(*ShardScheduler) {}
	runGitWatcher = func(*GitWatcher) {}

	postReq := func(t *testing.T, cmdLine string, opts server.UserOptions) (*httptest.ResponseRecorder, server.SimpleResponse) {
		t.Helper()
		body, err := json.Marshal(server.TaskRequest{
			CmdLine: base64.StdEncoding.EncodeToString([]byte(cmdLine)),
			Options: &opts,
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/gce-xfstests", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		runTests(rec, req, logEntry, nil, false)
		var resp server.SimpleResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to decode JSON response %q: %v", rec.Body.String(), err)
		}
		return rec, resp
	}

	var sharderAttempts int
	newShardScheduler = func(c server.TaskRequest, testID string) (*ShardScheduler, error) {
		sharderAttempts++
		if !reserveSharderID(testID) {
			return NewShardScheduler(c, testID)
		}
		s := &ShardScheduler{testID: testID, testRequest: c}
		sharderLock.Lock()
		delete(pendingSharders, testID)
		sharderMap[testID] = s
		sharderLock.Unlock()
		return s, nil
	}

	var watcherAttempts int
	newGitWatcher = func(c server.TaskRequest, testID string) (*GitWatcher, error) {
		watcherAttempts++
		if !reserveWatcherID(testID) {
			return NewGitWatcher(c, testID)
		}
		w := &GitWatcher{testID: testID, testRequest: c}
		watcherLock.Lock()
		delete(pendingWatchers, testID)
		watcherMap[testID] = w
		watcherLock.Unlock()
		return w, nil
	}

	t.Run("auto sharder skips active ID and updates response TestID", func(t *testing.T) {
		sharderAttempts = 0
		sharderLock.Lock()
		sharderMap["20261206190000"] = &ShardScheduler{testID: "20261206190000"}
		sharderLock.Unlock()

		seq := []string{"20261206190000", "20261206190001"}
		idx := 0
		getTimeStamp = func() string {
			id := seq[idx]
			idx++
			return id
		}

		rec, resp := postReq(t, "gce-xfstests ltm -c ext4/4k -g quick", server.UserOptions{})
		if rec.Code != http.StatusOK || !resp.Status {
			t.Fatalf("got code=%d resp=%+v, want 200 status=true", rec.Code, resp)
		}
		if resp.TestID != "20261206190001" {
			t.Fatalf("resp.TestID = %q, want %q", resp.TestID, "20261206190001")
		}
		if sharderAttempts != 2 {
			t.Fatalf("sharderAttempts = %d, want 2", sharderAttempts)
		}
		sharderLock.Lock()
		registered := sharderMap[resp.TestID]
		sharderLock.Unlock()
		if registered == nil || registered.testID != resp.TestID {
			t.Fatalf("expected sharder registered under %q, got %+v", resp.TestID, registered)
		}
	})

	t.Run("explicit sharder testrunid still returns 400 immediately", func(t *testing.T) {
		sharderAttempts = 0
		getTimeStamp = func() string {
			t.Fatal("getTimeStamp should not be called for explicit --testrunid")
			return ""
		}
		rec, resp := postReq(t, "gce-xfstests ltm -c ext4/4k -g quick", server.UserOptions{
			TestRunID: "20261206190000",
		})
		if rec.Code != http.StatusBadRequest || resp.Status {
			t.Fatalf("got code=%d resp=%+v, want 400 status=false", rec.Code, resp)
		}
		if resp.Msg != "testID 20261206190000 is already running" {
			t.Fatalf("resp.Msg = %q, want exact duplicate error", resp.Msg)
		}
		if sharderAttempts != 1 {
			t.Fatalf("sharderAttempts = %d, want 1", sharderAttempts)
		}
	})

	t.Run("auto sharder stops after maxAutoTestIDTries", func(t *testing.T) {
		sharderAttempts = 0
		ids := []string{
			"20261206191000",
			"20261206191001",
			"20261206191002",
			"20261206191003",
			"20261206191004",
		}
		sharderLock.Lock()
		for _, id := range ids {
			sharderMap[id] = &ShardScheduler{testID: id}
		}
		sharderLock.Unlock()

		idx := 0
		getTimeStamp = func() string {
			id := ids[idx]
			idx++
			return id
		}

		rec, resp := postReq(t, "gce-xfstests ltm -c ext4/4k -g quick", server.UserOptions{})
		if rec.Code != http.StatusBadRequest || resp.Status {
			t.Fatalf("got code=%d resp=%+v, want 400 status=false", rec.Code, resp)
		}
		if sharderAttempts != maxAutoTestIDTries {
			t.Fatalf("sharderAttempts = %d, want %d", sharderAttempts, maxAutoTestIDTries)
		}
		if !strings.Contains(resp.Msg, "is already running") {
			t.Fatalf("resp.Msg = %q, want already running error", resp.Msg)
		}
	})

	t.Run("auto watcher skips active ID and updates response TestID", func(t *testing.T) {
		watcherAttempts = 0
		watcherLock.Lock()
		watcherMap["20261206192000"] = &GitWatcher{testID: "20261206192000"}
		watcherLock.Unlock()

		seq := []string{"20261206192000", "20261206192001"}
		idx := 0
		getTimeStamp = func() string {
			id := seq[idx]
			idx++
			return id
		}

		rec, resp := postReq(t, "gce-xfstests ltm -c ext4/4k -g quick --watch main", server.UserOptions{
			BranchName: "main",
			GitRepo:    "https://github.com/tytso/ext4.git",
		})
		if rec.Code != http.StatusOK || !resp.Status {
			t.Fatalf("got code=%d resp=%+v, want 200 status=true", rec.Code, resp)
		}
		if resp.TestID != "20261206192001" {
			t.Fatalf("resp.TestID = %q, want %q", resp.TestID, "20261206192001")
		}
		if watcherAttempts != 2 {
			t.Fatalf("watcherAttempts = %d, want 2", watcherAttempts)
		}
		watcherLock.Lock()
		registered := watcherMap[resp.TestID]
		watcherLock.Unlock()
		if registered == nil || registered.testID != resp.TestID {
			t.Fatalf("expected watcher registered under %q, got %+v", resp.TestID, registered)
		}
	})

	t.Run("explicit watcher testrunid still returns 400 immediately", func(t *testing.T) {
		watcherAttempts = 0
		getTimeStamp = func() string {
			t.Fatal("getTimeStamp should not be called for explicit --testrunid")
			return ""
		}
		rec, resp := postReq(t, "gce-xfstests ltm -c ext4/4k -g quick --watch main", server.UserOptions{
			BranchName: "main",
			GitRepo:    "https://github.com/tytso/ext4.git",
			TestRunID:  "20261206192000",
		})
		if rec.Code != http.StatusBadRequest || resp.Status {
			t.Fatalf("got code=%d resp=%+v, want 400 status=false", rec.Code, resp)
		}
		if resp.Msg != "given testID is already linked with a watcher" {
			t.Fatalf("resp.Msg = %q, want exact duplicate error", resp.Msg)
		}
		if watcherAttempts != 1 {
			t.Fatalf("watcherAttempts = %d, want 1", watcherAttempts)
		}
	})
}

type failingResponseWriter struct {
	header http.Header
	status int
}

func (f *failingResponseWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (f *failingResponseWriter) WriteHeader(code int) {
	f.status = code
}

func (f *failingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("simulated broken pipe")
}

func TestRunTestsInternalReplayCacheAndIsolation(t *testing.T) {
	restoreXfs := parser.SetXfsPath(setupLTMFakeXfsRoot(t))
	defer restoreXfs()
	resetSharderGlobals(t)
	resetWatcherGlobals(t)

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	logEntry := logrus.NewEntry(logger)

	origNewSharder := newShardScheduler
	origRunSharder := runShardScheduler
	origForwardKCS := forwardKCS
	t.Cleanup(func() {
		newShardScheduler = origNewSharder
		runShardScheduler = origRunSharder
		forwardKCS = origForwardKCS
	})

	runShardScheduler = func(*ShardScheduler) {}
	var sharderCreates int
	var lastSharderReq server.TaskRequest
	newShardScheduler = func(c server.TaskRequest, testID string) (*ShardScheduler, error) {
		sharderCreates++
		lastSharderReq = c
		if !reserveSharderID(testID) {
			return NewShardScheduler(c, testID)
		}
		s := &ShardScheduler{testID: testID, testRequest: c}
		sharderLock.Lock()
		delete(pendingSharders, testID)
		sharderMap[testID] = s
		sharderLock.Unlock()
		return s, nil
	}

	cache := server.NewReplayCache(time.Hour, 64)

	makeInternalReq := func(t *testing.T, tr server.TaskRequest) *http.Request {
		t.Helper()
		b, err := json.Marshal(tr)
		if err != nil {
			t.Fatal(err)
		}
		return httptest.NewRequest(http.MethodPost, "/internal", bytes.NewReader(b))
	}

	baseInternal := server.TaskRequest{
		RequestID: "ltm-req-001",
		CmdLine:   base64.StdEncoding.EncodeToString([]byte("gce-xfstests ltm -c ext4/4k -g quick")),
		Options:   &server.UserOptions{GsKernel: "gs://bkt/bzImage"},
		ExtraOptions: &server.InternalOptions{
			TestID:    "20261206193000",
			Requester: server.KCSTest,
			Password:  "test-password",
		},
	}

	// 1. Wrong password returns 403 and does not populate or read the replay cache.
	badAuth := baseInternal
	badExtra := *baseInternal.ExtraOptions
	badExtra.Password = "wrong"
	badAuth.ExtraOptions = &badExtra
	badRec := httptest.NewRecorder()
	runTests(badRec, makeInternalReq(t, badAuth), logEntry, cache, true)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("bad password status = %d, want 403", badRec.Code)
	}
	if sharderCreates != 0 {
		t.Fatalf("sharderCreates = %d after 403, want 0", sharderCreates)
	}

	// 2. First valid call with a failing ResponseWriter commits before writing,
	//    does not panic, clears RequestID on stored TaskRequest, and replays 200 on retry.
	fw := &failingResponseWriter{}
	runTests(fw, makeInternalReq(t, baseInternal), logEntry, cache, true)
	if fw.status != http.StatusOK {
		t.Fatalf("first call status = %d, want 200", fw.status)
	}
	if sharderCreates != 1 {
		t.Fatalf("sharderCreates = %d, want 1", sharderCreates)
	}
	if lastSharderReq.RequestID != "" {
		t.Fatalf("stored sharder TaskRequest retained RequestID %q, want empty", lastSharderReq.RequestID)
	}

	// Retry with same request_id gets 200 replayed=true without starting a second sharder.
	retryRec := httptest.NewRecorder()
	runTests(retryRec, makeInternalReq(t, baseInternal), logEntry, cache, true)
	if retryRec.Code != http.StatusOK {
		t.Fatalf("retry status = %d, want 200; body=%q", retryRec.Code, retryRec.Body.String())
	}
	var retryResp server.SimpleResponse
	if err := json.Unmarshal(retryRec.Body.Bytes(), &retryResp); err != nil {
		t.Fatal(err)
	}
	if !retryResp.Status || !retryResp.Replayed || retryResp.TestID != "20261206193000" {
		t.Fatalf("unexpected retry response: %+v", retryResp)
	}
	if sharderCreates != 1 {
		t.Fatalf("sharderCreates after replay = %d, want 1", sharderCreates)
	}

	// 3. Reusing the same request_id with a different payload returns 409 Conflict.
	diffReq := baseInternal
	diffOpts := *baseInternal.Options
	diffOpts.GsKernel = "gs://bkt/other"
	diffReq.Options = &diffOpts
	conflictRec := httptest.NewRecorder()
	runTests(conflictRec, makeInternalReq(t, diffReq), logEntry, cache, true)
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409; body=%q", conflictRec.Code, conflictRec.Body.String())
	}

	// 4. External /gce-xfstests requests bypass the replay cache even with a request_id,
	//    and still clear RequestID before storing/forwarding.
	forwardedCh := make(chan server.TaskRequest, 2)
	forwardKCS = func(req server.TaskRequest, _ string) error {
		forwardedCh <- req
		return nil
	}
	extBody, err := json.Marshal(server.TaskRequest{
		RequestID: "ext-req-ignored",
		CmdLine:   base64.StdEncoding.EncodeToString([]byte("gce-xfstests ltm -c ext4/4k -g quick --commit HEAD")),
		Options: &server.UserOptions{
			CommitID:  "HEAD",
			GitRepo:   "https://github.com/tytso/ext4.git",
			TestRunID: "ext-run-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		runTests(rec, httptest.NewRequest(http.MethodPost, "/gce-xfstests", bytes.NewReader(extBody)), logEntry, cache, false)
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
		case fwd := <-forwardedCh:
			if fwd.RequestID != "" {
				t.Fatalf("forwarded TaskRequest retained RequestID %q, want empty", fwd.RequestID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for forwardKCS")
		}
	}
}

func TestValidateTaskCmdLineConditionalLists(t *testing.T) {
	root := setupLTMFakeXfsRoot(t)
	restoreXfs := parser.SetXfsPath(root)
	defer restoreXfs()

	ext4Dir := filepath.Join(root, "fs", "ext4", "cfg")
	if err := os.WriteFile(filepath.Join(ext4Dir, "64k"), []byte("# cfg\n"), 0644); err != nil {
		t.Fatal(err)
	}
	onlyNew := "#if LINUX_VERSION_CODE >= KERNEL_VERSION(6,19,0) && BITS_PER_LONG == 64\n64k\n#endif\n"
	if err := os.WriteFile(filepath.Join(ext4Dir, "only_new.list"), []byte(onlyNew), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ext4Dir, "empty.list"), []byte("// empty\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ext4Dir, "broken.list"), []byte("# bad directive\n4k\n"), 0644); err != nil {
		t.Fatal(err)
	}

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	logEntry := logrus.NewEntry(logger)

	makeReq := func(cmd, arch string) server.TaskRequest {
		return server.TaskRequest{
			CmdLine: base64.StdEncoding.EncodeToString([]byte(cmd)),
			Options: &server.UserOptions{
				CommitID: "HEAD",
				GitRepo:  "https://github.com/tytso/ext4.git",
				Arch:     arch,
			},
		}
	}

	// Conditional-only list passes pre-validation before KCS builds the kernel.
	if err := validateTaskCmdLine(makeReq("gce-xfstests ltm -c ext4/only_new -g quick --commit HEAD", "amd64"), logEntry); err != nil {
		t.Fatalf("expected conditional-only list to pass pre-validation, got: %v", err)
	}

	// R3 per-FS group validation still catches btrfs-only group on ext4/only_new.
	if err := validateTaskCmdLine(makeReq("gce-xfstests ltm -c ext4/only_new -g balance --commit HEAD", "amd64"), logEntry); err == nil || !strings.Contains(err.Error(), `test group "balance" has no tests for ext4`) {
		t.Fatalf("expected R3 group error for ext4/only_new -g balance, got: %v", err)
	}

	// Unconditionally empty list is still rejected.
	if err := validateTaskCmdLine(makeReq("gce-xfstests ltm -c ext4/empty -g quick --commit HEAD", "amd64"), logEntry); err == nil || !strings.Contains(err.Error(), "empty.list is empty") {
		t.Fatalf("expected empty list error, got: %v", err)
	}

	// Malformed # directive is caught immediately at pre-validation time.
	if err := validateTaskCmdLine(makeReq("gce-xfstests ltm -c ext4/broken -g quick --commit HEAD", "amd64"), logEntry); err == nil || !strings.Contains(err.Error(), "failed to preprocess ext4/broken.list") {
		t.Fatalf("expected cpp error for broken.list, got: %v", err)
	}
}

func TestResolveKernelAndConfigs(t *testing.T) {
	root := setupLTMFakeXfsRoot(t)
	restoreXfs := parser.SetXfsPath(root)
	defer restoreXfs()

	ext4Dir := filepath.Join(root, "fs", "ext4", "cfg")
	for _, cfg := range []string{"64k", "arm64_only"} {
		if err := os.WriteFile(filepath.Join(ext4Dir, cfg), []byte("# cfg\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	allList := strings.Join([]string{
		"4k",
		"1k",
		"#if LINUX_VERSION_CODE >= KERNEL_VERSION(6,19,0) && BITS_PER_LONG == 64",
		"64k",
		"#endif",
		"#ifdef ARCH_ARM64",
		"arm64_only",
		"#endif",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(ext4Dir, "all.list"), []byte(allList), 0644); err != nil {
		t.Fatal(err)
	}
	onlyNew := "#if LINUX_VERSION_CODE >= KERNEL_VERSION(6,19,0) && BITS_PER_LONG == 64\n64k\n#endif\n"
	if err := os.WriteFile(filepath.Join(ext4Dir, "only_new.list"), []byte(onlyNew), 0644); err != nil {
		t.Fatal(err)
	}

	stubPath := filepath.Join(t.TempDir(), "fake-gce-xfstests")
	stubScript := "#!/bin/bash\n" +
		"if test \"$1\" = \"get-kernel-info\"; then\n" +
		"    echo \"KERNEL_ARCH=${FAKE_KERNEL_ARCH}\"\n" +
		"    echo \"KERNEL_VERSION=${FAKE_KERNEL_VERSION}\"\n" +
		"    if test -n \"${FAKE_KERNEL_RELEASE}\"; then\n" +
		"        echo \"KERNEL_RELEASE=${FAKE_KERNEL_RELEASE}\"\n" +
		"    fi\n" +
		"    exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(stubPath, []byte(stubScript), 0755); err != nil {
		t.Fatal(err)
	}

	origPath := gceXfstestsPath
	origEnv := gceXfstestsEnv
	t.Cleanup(func() {
		gceXfstestsPath = origPath
		gceXfstestsEnv = origEnv
	})
	gceXfstestsPath = stubPath

	cases := []struct {
		name        string
		origCmd     string
		gsKernel    string
		reqArch     string
		fakeArch    string
		fakeVer     string
		fakeRel     string
		wantConfigs []string
		wantErr     string
		wantWarn    bool
	}{
		{
			name:        "6.19 amd64 includes 64k",
			origCmd:     "gce-xfstests ltm -c ext4/all -g quick",
			gsKernel:    "gs://bkt/bzImage",
			reqArch:     "amd64",
			fakeArch:    "amd64",
			fakeVer:     "6.19.0-rc1",
			wantConfigs: []string{"ext4/4k", "ext4/1k", "ext4/64k"},
		},
		{
			name:        "6.18 amd64 excludes 64k",
			origCmd:     "gce-xfstests ltm -c ext4/all -g quick",
			gsKernel:    "gs://bkt/bzImage",
			reqArch:     "amd64",
			fakeArch:    "amd64",
			fakeVer:     "6.18.4",
			wantConfigs: []string{"ext4/4k", "ext4/1k"},
		},
		{
			name:        "6.19 arm64 includes 64k and arm64_only",
			origCmd:     "gce-xfstests ltm -c ext4/all -g quick",
			gsKernel:    "gs://bkt/Image",
			reqArch:     "amd64",
			fakeArch:    "arm64",
			fakeVer:     "v6.19-rc2",
			wantConfigs: []string{"ext4/4k", "ext4/1k", "ext4/64k", "ext4/arm64_only"},
		},
		{
			name:        "6.19 i386 excludes 64k",
			origCmd:     "gce-xfstests ltm -c ext4/all -g quick",
			gsKernel:    "gs://bkt/bzImage",
			reqArch:     "i386",
			fakeArch:    "i386",
			fakeVer:     "6.19.0",
			wantConfigs: []string{"ext4/4k", "ext4/1k"},
		},
		{
			name:        "ambiguous x86 kernelArch falls back to request arch amd64",
			origCmd:     "gce-xfstests ltm -c ext4/all -g quick",
			gsKernel:    "gs://bkt/bzImage",
			reqArch:     "amd64",
			fakeArch:    "x86",
			fakeVer:     "6.19.0",
			wantConfigs: []string{"ext4/4k", "ext4/1k", "ext4/64k"},
		},
		{
			name:        "ambiguous x86 kernelArch falls back to request arch i386",
			origCmd:     "gce-xfstests ltm -c ext4/all -g quick",
			gsKernel:    "gs://bkt/bzImage",
			reqArch:     "i386",
			fakeArch:    "x86",
			fakeVer:     "6.19.0",
			wantConfigs: []string{"ext4/4k", "ext4/1k"},
		},
		{
			name:        "conditional-only list succeeds after getKernelInfo resolves 6.19",
			origCmd:     "gce-xfstests ltm -c ext4/only_new -g quick",
			gsKernel:    "gs://bkt/bzImage",
			reqArch:     "amd64",
			fakeArch:    "amd64",
			fakeVer:     "6.19.0",
			wantConfigs: []string{"ext4/64k"},
		},
		{
			name:     "conditional-only list fails after getKernelInfo resolves 6.18",
			origCmd:  "gce-xfstests ltm -c ext4/only_new -g quick",
			gsKernel: "gs://bkt/bzImage",
			reqArch:  "amd64",
			fakeArch: "amd64",
			fakeVer:  "6.18.0",
			wantErr:  "only_new.list is empty",
		},
		{
			name:        "non-numeric git version falls back to KERNEL_RELEASE >= 6.19",
			origCmd:     "gce-xfstests ltm -c ext4/all -g quick",
			gsKernel:    "gs://bkt/bzImage",
			reqArch:     "amd64",
			fakeArch:    "amd64",
			fakeVer:     "next-20261205",
			fakeRel:     "6.19.0-rc1-next-20261205",
			wantConfigs: []string{"ext4/4k", "ext4/1k", "ext4/64k"},
		},
		{
			name:        "non-numeric git version falls back to KERNEL_RELEASE < 6.19",
			origCmd:     "gce-xfstests ltm -c ext4/all -g quick",
			gsKernel:    "gs://bkt/bzImage",
			reqArch:     "amd64",
			fakeArch:    "amd64",
			fakeVer:     "ext4_for_linus-20261206",
			fakeRel:     "6.18.4",
			wantConfigs: []string{"ext4/4k", "ext4/1k"},
		},
		{
			name:        "non-numeric git version without KERNEL_RELEASE warns",
			origCmd:     "gce-xfstests ltm -c ext4/all -g quick",
			gsKernel:    "gs://bkt/bzImage",
			reqArch:     "amd64",
			fakeArch:    "amd64",
			fakeVer:     "next-20261205",
			wantConfigs: []string{"ext4/4k", "ext4/1k"},
			wantWarn:    true,
		},
		{
			name:        "kernel none warns and defaults conservatively",
			origCmd:     "gce-xfstests ltm -c ext4/all -g quick",
			gsKernel:    "",
			reqArch:     "amd64",
			wantConfigs: []string{"ext4/4k", "ext4/1k"},
			wantWarn:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gceXfstestsEnv = map[string]string{
				"FAKE_KERNEL_ARCH":    tc.fakeArch,
				"FAKE_KERNEL_VERSION": tc.fakeVer,
				"FAKE_KERNEL_RELEASE": tc.fakeRel,
			}
			var logBuf bytes.Buffer
			logger := logrus.New()
			logger.SetOutput(&logBuf)
			logger.SetLevel(logrus.WarnLevel)

			s := &ShardScheduler{
				origCmd:       tc.origCmd,
				gsKernel:      tc.gsKernel,
				kernelVersion: unknownKernelVersion,
				arch:          tc.reqArch,
				log:           logrus.NewEntry(logger),
			}
			err := s.resolveKernelAndConfigs()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("resolveKernelAndConfigs() err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveKernelAndConfigs() unexpected error: %v", err)
			}
			if !reflect.DeepEqual(s.configs, tc.wantConfigs) {
				t.Errorf("configs = %v, want %v", s.configs, tc.wantConfigs)
			}
			if tc.fakeVer != "" && s.getKernelVersion() != tc.fakeVer {
				t.Errorf("kernelVersion = %q, want display tag %q preserved", s.getKernelVersion(), tc.fakeVer)
			}
			hasWarn := strings.Contains(logBuf.String(), "level=warning")
			if tc.wantWarn && !hasWarn {
				t.Errorf("expected warning in logs, got %q", logBuf.String())
			}
			if !tc.wantWarn && hasWarn {
				t.Errorf("unexpected warning in logs: %q", logBuf.String())
			}
		})
	}
}

func TestSharderTestListFileProbeShardAndInfo(t *testing.T) {
	tmp := t.TempDir()
	logDir := filepath.Join(tmp, "run") + "/"
	aggDir := filepath.Join(tmp, "agg") + "/"
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(aggDir, 0755); err != nil {
		t.Fatal(err)
	}

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	logEntry := logrus.NewEntry(logger)

	sharder := &ShardScheduler{
		testID:    "tl-test",
		origCmd:   "ltm -c ext4/4k --test-list failed.txt -g quick",
		gsBucket:  "bkt",
		gsKernel:  "gs://bkt/bzImage",
		validArgs: []string{"-g", "quick"},
		testList:  []string{"generic/001", "ext4/002"},
		log:       logEntry,
		logDir:    logDir,
		aggDir:    aggDir,
	}

	if err := sharder.writeTestListFile(); err != nil {
		t.Fatalf("writeTestListFile failed: %v", err)
	}
	wantPath := logDir + "test-list"
	if sharder.testListPath != wantPath {
		t.Fatalf("testListPath = %q, want %q", sharder.testListPath, wantPath)
	}
	data, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("reading test-list failed: %v", err)
	}
	if string(data) != "generic/001\next4/002\n" {
		t.Fatalf("test-list content = %q, want %q", string(data), "generic/001\next4/002\n")
	}

	// Both probe args and shard args include --test-list <path> before validArgs.
	probeArgs := buildProbeArgs(sharder, "ext4/4k", "any")
	foundProbe := false
	for i := 0; i+1 < len(probeArgs); i++ {
		if probeArgs[i] == "--test-list" && probeArgs[i+1] == wantPath {
			foundProbe = true
		}
	}
	if !foundProbe {
		t.Fatalf("probeArgs missing --test-list %s: %v", wantPath, probeArgs)
	}

	shard := NewShardWorker(sharder, "aa", "ext4/4k", "us-central1-c", ResourceReq{MachineType: "e2-standard-2"})
	foundShard := false
	for i := 0; i+1 < len(shard.args); i++ {
		if shard.args[i] == "--test-list" && shard.args[i+1] == wantPath {
			foundShard = true
		}
	}
	if !foundShard {
		t.Fatalf("shard.args missing --test-list %s: %v", wantPath, shard.args)
	}
	sharder.shards = []*ShardWorker{shard}

	// createInfo copies test-list into ltm_logs/.
	sharder.createInfo()
	copied, err := os.ReadFile(aggDir + "ltm_logs/test-list")
	if err != nil {
		t.Fatalf("expected ltm_logs/test-list copy, got error: %v", err)
	}
	if string(copied) != "generic/001\next4/002\n" {
		t.Fatalf("ltm_logs/test-list = %q", string(copied))
	}
}

func TestWatcherAndKCSForwardPreserveTestList(t *testing.T) {
	restoreXfs := parser.SetXfsPath(setupLTMFakeXfsRoot(t))
	defer restoreXfs()

	// 1. Watcher cloneTaskRequest preserves and deep-copies TestList.
	w := &GitWatcher{
		testRequest: server.TaskRequest{
			CmdLine: base64.StdEncoding.EncodeToString([]byte("ltm -c ext4/4k --watch main --test-list failed.txt")),
			Options: &server.UserOptions{
				BranchName: "main",
				GitRepo:    "https://github.com/tytso/ext4.git",
				TestList:   []string{"generic/001", "ext4/002"},
			},
			ExtraOptions: &server.InternalOptions{
				Requester: server.LTMBuild,
			},
		},
	}
	cloned := w.cloneTaskRequest("deadbeef", "watch-0001")
	if !reflect.DeepEqual(cloned.Options.TestList, []string{"generic/001", "ext4/002"}) {
		t.Fatalf("cloned TestList = %v, want [generic/001 ext4/002]", cloned.Options.TestList)
	}
	cloned.Options.TestList[0] = "generic/999"
	if w.testRequest.Options.TestList[0] != "generic/001" {
		t.Fatalf("mutating cloned TestList mutated watcher's original slice")
	}

	// 2. runTests forwards TestList to KCS for --commit and rejects missing test_list.
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	logEntry := logrus.NewEntry(logger)

	calledCh := make(chan server.TaskRequest, 2)
	origForwardKCS := forwardKCS
	forwardKCS = func(req server.TaskRequest, testID string) error {
		calledCh <- req
		return nil
	}
	defer func() { forwardKCS = origForwardKCS }()

	cmd := base64.StdEncoding.EncodeToString([]byte("gce-xfstests ltm -c ext4/4k --commit HEAD --test-list failed.txt"))
	body, err := json.Marshal(server.TaskRequest{
		CmdLine: cmd,
		Options: &server.UserOptions{
			CommitID:  "HEAD",
			GitRepo:   "https://github.com/tytso/ext4.git",
			TestRunID: "test-commit-testlist",
			TestList:  []string{"generic/001", "ext4/002"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/gce-xfstests", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	runTests(rec, req, logEntry, nil, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("commit with test_list failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	forwarded := <-calledCh
	if !reflect.DeepEqual(forwarded.Options.TestList, []string{"generic/001", "ext4/002"}) {
		t.Fatalf("forwarded KCS request TestList = %v, want [generic/001 ext4/002]", forwarded.Options.TestList)
	}

	// 3. bisectReportRequest preserves TestList.
	bs := &ShardScheduler{
		testID: "bisect-run-1234abcd",
		testRequest: server.TaskRequest{
			CmdLine: cmd,
			Options: &server.UserOptions{
				TestList: []string{"generic/001", "ext4/002"},
			},
			ExtraOptions: &server.InternalOptions{
				TestID:    "bisect-run-1234abcd",
				Requester: server.KCSBisectStep,
			},
		},
		testResult: server.Pass,
	}
	breq, err := bs.bisectReportRequest()
	if err != nil {
		t.Fatalf("bisectReportRequest failed: %v", err)
	}
	if !reflect.DeepEqual(breq.Options.TestList, []string{"generic/001", "ext4/002"}) {
		t.Fatalf("bisectReportRequest lost TestList: %v", breq.Options.TestList)
	}
}
