package main

import (
	"testing"

	"thunk.org/gce-server/util/git"
	"thunk.org/gce-server/util/server"
)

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
