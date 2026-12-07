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
		runTests(rec, req, logEntry, false)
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
		runTests(rec, req, logEntry, false)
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
