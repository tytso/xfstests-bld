package main

import (
	"testing"

	"thunk.org/gce-server/util/git"
	"thunk.org/gce-server/util/server"
)

func TestIsTestRunningStatus(t *testing.T) {
	preTest := []string{
		"",
		"waiting for launch",
		"launching",
		"failed to launch",
		"14:22 fetching config completed, gce_resolve_and_fetch_config returned 0",
		"14:22 fetching cert completed, gcs_cp returned 0",
		"14:22 do_kexec file found, using it",
		"14:22 kexec to test kernel",
		"14:22 kexec failed?!?",
		"14:22 disk setup",
		"14:22 setup complete",
		"14:22 warning: falling back to root gce_xfstests.config",
		"14:22 ext4/4k shutting down",
		"14:22 ext4/4k tests complete",
	}
	for _, s := range preTest {
		if isTestRunningStatus(s) {
			t.Errorf("isTestRunningStatus(%q) = true, want false", s)
		}
	}

	running := []string{
		"14:22 ext4/4k 0% generic/001",
		"14:22 ext4/4k --% generic/001",
		"14:22 ext4/4k 42% generic/475",
		"14:22 ext4:overlay/small 5% overlay/001",
		"14:22 ext4/4k already run",
	}
	for _, s := range running {
		if !isTestRunningStatus(s) {
			t.Errorf("isTestRunningStatus(%q) = false, want true", s)
		}
	}
}

func TestDefaultResultUpgradedToErrorOnBisectAndWatcher(t *testing.T) {
	resetWatcherGlobals(t)

	sharder := &ShardScheduler{
		testID:     "bisect-1234abcd",
		testResult: server.DefaultResult,
		testRequest: server.TaskRequest{
			ExtraOptions: &server.InternalOptions{
				TestID:    "bisect-1234abcd",
				Requester: server.KCSBisectStep,
			},
		},
	}
	req, err := sharder.bisectReportRequest()
	if err != nil {
		t.Fatal(err)
	}
	if req.ExtraOptions.TestResult != server.Error {
		t.Fatalf("expected DefaultResult upgraded to server.Error for bisect, got %v", req.ExtraOptions.TestResult)
	}

	repoURL, _, _ := initLocalOriginRepo(t)
	remote, err := git.NewRemoteRepository(repoURL, "main")
	if err != nil {
		t.Fatal(err)
	}
	w := newTestGitWatcher(t, "watch-err", repoURL, remote)
	defer w.Clean()
	watcherLock.Lock()
	watcherMap[w.testID] = w
	watcherLock.Unlock()
	childID := w.recordNewBuild("1234567890abcdef")

	sharderW := &ShardScheduler{
		testID:     childID,
		testResult: server.DefaultResult,
	}
	sharderW.sendWatcherResult()
	if got := w.Info().Tests[0].Status; got != "error" {
		t.Fatalf("expected watcher status 'error' on DefaultResult unwind, got %q", got)
	}
}
