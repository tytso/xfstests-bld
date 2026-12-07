package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"thunk.org/gce-server/util/check"
	"thunk.org/gce-server/util/email"
	"thunk.org/gce-server/util/gcp"
	"thunk.org/gce-server/util/git"
	"thunk.org/gce-server/util/logging"
	"thunk.org/gce-server/util/parser"
	"thunk.org/gce-server/util/server"

	"github.com/sirupsen/logrus"
)

// GitBisector performs a git bisect operation on a repo branch.
// Each bisector keeps a unique repository to save the states for bisect
// progress.
type GitBisector struct {
	testID  string
	origCmd string

	gsBucket       string
	bucketSubdir   string
	reportReceiver string
	testRequest    server.TaskRequest
	testHistory    []string
	stepHistory    []server.TestInfo

	repo           *git.Repository
	opMu           sync.Mutex
	stateMu        sync.RWMutex
	finished       bool
	cleaned        bool
	activeOps      int
	badCommit      string
	goodCommits    []string
	currentTestID  string
	currentCommit  string
	stepsDone      int
	stepsLeft      int
	stepsLeftKnown bool
	lastActive     time.Time
	done           chan struct{}
	cleanOnce      sync.Once
	noticeOnce     sync.Once

	logDir     string
	resultsDir string
	log        *logrus.Entry
}

const (
	// bisectorTimeout defines the max idle time before a bisector get cleaned.
	bisectorTimeout = 4 * time.Hour
	checkInterval   = 5 * time.Minute
)

// bisectorMap indexes bisectors by testID which are guaranteed to be unique.
var (
	bisectorMap      = make(map[string]*GitBisector)
	pendingBisectors = make(map[string]bool)
	bisectorLock     sync.Mutex
)

// NewGitBisector constructs a new git bisect manager from a bisect request.
// The repo is initialized with a git bisect session.
// Creates a monitor goroutine that removes expired bisectors.
func NewGitBisector(c server.TaskRequest, testID string) (*GitBisector, error) {
	if err := check.ValidateTestID(testID); err != nil {
		return nil, fmt.Errorf("invalid testID: %w", err)
	}
	if c.Options == nil {
		return nil, fmt.Errorf("missing options in bisect request")
	}
	if c.Options.BadCommit != "" {
		if err := check.ValidateGitRef(c.Options.BadCommit); err != nil {
			return nil, fmt.Errorf("invalid badCommit: %w", err)
		}
	}
	if c.Options.GoodCommit == "" {
		return nil, fmt.Errorf("missing goodCommit in bisect request")
	}
	goodCommits := strings.Split(c.Options.GoodCommit, "|")
	for _, rev := range goodCommits {
		if err := check.ValidateGitRef(rev); err != nil {
			return nil, fmt.Errorf("invalid goodCommit %q: %w", rev, err)
		}
	}
	if c.Options.BucketSubdir != "" {
		if err := check.ValidateBucketSubdir(c.Options.BucketSubdir); err != nil {
			return nil, fmt.Errorf("invalid bucket_subdir: %w", err)
		}
	}
	if c.Options.KConfig != "" {
		if err := check.ValidateGSURI(c.Options.KConfig); err != nil {
			return nil, fmt.Errorf("invalid kconfig: %w", err)
		}
	}
	if c.Options.Arch != "" {
		if err := check.ValidateArch(c.Options.Arch); err != nil {
			return nil, fmt.Errorf("invalid arch: %w", err)
		}
	}
	if c.Options.KConfigOpts != "" {
		if err := check.ValidateBuildOpts(c.Options.KConfigOpts); err != nil {
			return nil, fmt.Errorf("invalid kconfig_opts: %w", err)
		}
	}
	if c.Options.KbuildOpts != "" {
		if err := check.ValidateBuildOpts(c.Options.KbuildOpts); err != nil {
			return nil, fmt.Errorf("invalid kbuild_opts: %w", err)
		}
	}
	for _, addr := range []string{c.Options.ReportEmail, c.Options.ReportFailEmail} {
		if addr != "" {
			if err := check.ValidateEmailList(addr); err != nil {
				return nil, fmt.Errorf("invalid email option: %w", err)
			}
		}
	}

	logDir := logging.KCSLogDir + testID + "/"
	err := check.CreateDir(logDir)
	if err != nil {
		return nil, err
	}

	logFile := logDir + "run.log"
	log := logging.InitLogger(logFile)
	initOK := false
	defer func() {
		if !initOK {
			logging.CloseLog(log)
		}
	}()
	log.Info("Initiating git bisector")

	resultsDir := logDir + "results/"
	err = check.CreateDir(resultsDir)
	check.Panic(err, log, "Failed to create dir")

	bucketSubdir, _ := gcp.GceConfig().Get("BUCKET_SUBDIR")
	if c.Options.BucketSubdir != "" {
		bucketSubdir = c.Options.BucketSubdir
	}
	if bucketSubdir == "" {
		bucketSubdir = "results"
	}
	err = check.ValidateBucketSubdir(bucketSubdir)
	check.Panic(err, log, "Invalid bucket_subdir")

	gsBucket, err := gcp.GceConfig().Get("GS_BUCKET")
	check.Panic(err, log, "Failed to get gs bucket config")

	origCmd, err := parser.DecodeCmd(c.CmdLine)
	check.Panic(err, log, "Failed to decode cmdline")

	w := log.WithField("cmd", "bisectInit").Writer()
	defer w.Close()

	repo, err := git.NewBisectRepository(testID, c.Options.GitRepo, w)
	check.Panic(err, log, "Failed to clone repo")

	badCommit := c.Options.BadCommit

	bisector := GitBisector{
		testID:  testID,
		origCmd: origCmd,

		gsBucket:       gsBucket,
		bucketSubdir:   bucketSubdir,
		reportReceiver: c.Options.ReportEmail,
		testRequest:    c,
		testHistory:    []string{},
		stepHistory:    []server.TestInfo{},

		repo:        repo,
		finished:    false,
		badCommit:   badCommit,
		goodCommits: goodCommits,
		lastActive:  time.Now(),
		done:        make(chan struct{}),

		logDir:     logDir,
		resultsDir: resultsDir,
		log:        log,
	}

	go func() {
		ticker := time.NewTicker(checkInterval)
		defer ticker.Stop()
		for {
			select {
			case <-bisector.done:
				return
			case <-ticker.C:
				if bisector.CheckActive() {
					return
				}
			}
		}
	}()

	initOK = true
	return &bisector, nil
}

func (bisector *GitBisector) touch() {
	bisector.stateMu.Lock()
	bisector.lastActive = time.Now()
	bisector.stateMu.Unlock()
}

func (bisector *GitBisector) beginOp() bool {
	bisector.stateMu.Lock()
	defer bisector.stateMu.Unlock()
	if bisector.cleaned {
		return false
	}
	bisector.activeOps++
	bisector.lastActive = time.Now()
	return true
}

func (bisector *GitBisector) endOp() {
	bisector.stateMu.Lock()
	bisector.activeOps--
	bisector.lastActive = time.Now()
	bisector.stateMu.Unlock()
}

// Start starts the bisect.
func (bisector *GitBisector) Start() {
	bisector.touch()
	bisector.log.Debug("Git bisect Start")

	w := bisector.log.WithField("cmd", "bisectStart").Writer()
	defer w.Close()

	bisector.log.Debug("Validate commits")

	bisector.stateMu.RLock()
	badCommit := bisector.badCommit
	goodCommits := make([]string, len(bisector.goodCommits))
	copy(goodCommits, bisector.goodCommits)
	bisector.stateMu.RUnlock()

	valid, err := bisector.repo.Valid(badCommit, w)
	if !valid && !strings.HasPrefix(badCommit, "origin/") {
		badCommit = "origin/" + badCommit
		valid, err = bisector.repo.Valid(badCommit, w)
	}
	check.Panic(err, bisector.log, "Failed to validate badCommit")

	for i, rev := range goodCommits {
		valid, err = bisector.repo.Valid(rev, w)
		if !valid && !strings.HasPrefix(rev, "origin/") {
			goodCommits[i] = "origin/" + rev
			valid, err = bisector.repo.Valid(goodCommits[i], w)
		}
		check.Panic(err, bisector.log, "Failed to validate goodCommit")
	}

	finished, stepsLeft, err := bisector.repo.BisectStart(badCommit, goodCommits, w)
	check.Panic(err, bisector.log, "Failed to start bisect")

	bisector.stateMu.Lock()
	bisector.badCommit = badCommit
	bisector.goodCommits = goodCommits
	bisector.finished = finished
	if stepsLeft >= 0 {
		bisector.stepsLeft = stepsLeft
		bisector.stepsLeftKnown = true
	} else {
		bisector.stepsLeft = 0
		bisector.stepsLeftKnown = false
	}
	bisector.stateMu.Unlock()
}

func (bisector *GitBisector) recordStepResult(testResult server.ResultType) {
	bisector.stateMu.Lock()
	if n := len(bisector.stepHistory); n > 0 {
		last := &bisector.stepHistory[n-1]
		if last.Status == "building" || last.Status == "running" {
			last.Status = testResult.String()
			last.UpdateTime = time.Now().Format(time.Stamp)
		}
	}
	bisector.stateMu.Unlock()
}

// Step executes one step of git bisect. It stores the test result and related info.
func (bisector *GitBisector) Step(testResult server.ResultType) {
	bisector.touch()
	bisector.log.WithField("testResult", testResult).Debug("Git bisect step")

	bisector.stateMu.RLock()
	alreadyFinished := bisector.finished
	bisector.stateMu.RUnlock()

	if !alreadyFinished {
		bisector.recordStepResult(testResult)

		w := bisector.log.WithField("cmd", "bisectStep").Writer()
		defer w.Close()

		finished, stepsLeft, err := bisector.repo.BisectStep(testResult, w)
		check.Panic(err, bisector.log, "Failed to perform a bisect step")

		bisector.stateMu.Lock()
		bisector.finished = finished
		if testResult != server.Error {
			bisector.stepsDone++
		}
		if stepsLeft >= 0 {
			bisector.stepsLeft = stepsLeft
			bisector.stepsLeftKnown = true
		} else {
			bisector.stepsLeft = 0
			bisector.stepsLeftKnown = false
		}
		bisector.stateMu.Unlock()
	}
}

// Finish checks whether bisect finishes and perform result aggregation if true.
// It fetches and aggregates test results and send bisect log as email.
func (bisector *GitBisector) Finish() bool {
	bisector.stateMu.RLock()
	finished := bisector.finished
	bisector.stateMu.RUnlock()
	if !finished {
		return false
	}

	bisector.log.Info("Git bisect finished")
	defer bisector.Clean()

	gce, err := gcp.NewService(bisector.gsBucket)
	if !check.NoError(err, bisector.log, "Failed to connect to GCE service") {
		return true
	}
	defer gce.Close()

	bisector.aggResults(gce)
	bisector.packResults(gce)
	bisector.emailReport()

	return true
}

func (bisector *GitBisector) aggResults(gce *gcp.Service) {
	bisector.log.Info("Fetching test results")
	file, err := os.Create(bisector.resultsDir + "report")
	if !check.NoError(err, bisector.log, "Failed to create file") {
		return
	}
	defer file.Close()

	fmt.Fprint(file, bisector.Info().String())

	bisector.stateMu.RLock()
	history := make([]string, len(bisector.testHistory))
	copy(history, bisector.testHistory)
	bisector.stateMu.RUnlock()

	for _, testID := range history {
		fmt.Fprintf(file, "\n============TEST %s============\n", testID)
		reportFile, err := bisector.getResults(testID, gce)
		if err == nil {
			sourceFile, err := os.Open(reportFile)
			if check.NoError(err, bisector.log, "Failed to open file") {
				_, err = io.Copy(file, sourceFile)
				check.NoError(err, bisector.log, "Failed to copy file")

				sourceFile.Close()
			}
		}
		if err != nil {
			fmt.Fprintf(file, "No test results available, check prior emails or log for errors\n")
		}
	}
}

func (bisector *GitBisector) getResults(testID string, gce *gcp.Service) (string, error) {
	if err := check.ValidateTestID(testID); err != nil {
		return "", fmt.Errorf("invalid testID: %w", err)
	}
	prefix := fmt.Sprintf("%s/results.%s-%s.", bisector.bucketSubdir, server.LTMUserName, testID)
	resultFiles, err := gce.GetFileNames(prefix)
	if !check.NoError(err, bisector.log, "Failed to get GS filenames") {
		return "", err
	}

	url := check.SelectResultTarball(bisector.gsBucket, resultFiles)
	if url != "" {
		bisector.log.WithField("resultURL", url).Debug("Found result file url")

		cmd := exec.Command("gce-xfstests", "get-results",
			"--unpack-dir", bisector.logDir, url)
		cmdLog := bisector.log.WithField("cmd", cmd.String())
		w := cmdLog.Writer()
		defer w.Close()
		err := check.Run(cmd, check.RootDir, check.EmptyEnv, w, w)
		if !check.NoError(err, cmdLog, "Failed to run get-results") {
			return "", err
		}

		tmpResultsDir := fmt.Sprintf("%s/results-%s-%s",
			bisector.logDir, server.LTMUserName, testID)
		unpackedResultsDir := bisector.logDir + "results/" + testID + "/"

		if check.DirExists(tmpResultsDir) {
			os.RemoveAll(unpackedResultsDir)
			err = os.Rename(tmpResultsDir, unpackedResultsDir)
			if !check.NoError(err, bisector.log, "Failed to move dir") {
				return "", err
			}
		} else {
			return "", fmt.Errorf("Failed to find unpacked result files")
		}
		reportFile := unpackedResultsDir + "report"
		if !check.FileExists(reportFile) {
			return "", fmt.Errorf("test results found but failed to get report file")
		}
		return reportFile, nil
	}

	return "", fmt.Errorf("Failed to get test result")
}

func (bisector *GitBisector) packResults(gce *gcp.Service) {
	bisector.log.Info("Packing test results")
	aggFile := fmt.Sprintf("%sresults.%s-%s-bisector", bisector.logDir, server.LTMUserName, bisector.testID)

	cmd := exec.Command("tar", "-cf", aggFile+".tar", "-C", bisector.resultsDir, ".")
	cmdLog := bisector.log.WithField("cmd", cmd.Args)
	w1 := cmdLog.Writer()
	defer w1.Close()
	err := check.Run(cmd, check.RootDir, check.EmptyEnv, w1, w1)
	if !check.NoError(err, cmdLog, "Failed to create tarball") {
		return
	}

	cmd = exec.Command("xz", "-6ef", aggFile+".tar")
	cmdLog = bisector.log.WithField("cmd", cmd.Args)
	w2 := cmdLog.Writer()
	defer w2.Close()
	err = check.Run(cmd, check.RootDir, check.EmptyEnv, w2, w2)
	if !check.NoError(err, cmdLog, "Failed to create xz compressed tarball") {
		return
	}

	bisector.log.Info("Uploading repacked results tarball")
	gsPath := fmt.Sprintf("%s/results.%s-%s-bisector.tar.xz", bisector.bucketSubdir, server.LTMUserName, bisector.testID)
	err = gce.UploadFile(aggFile+".tar.xz", gsPath)
	if !check.NoError(err, bisector.log, "Failed to upload results tarball") {
		return
	}

	bisector.log.Info("Removing separate results tarball")
	bisector.stateMu.RLock()
	history := make([]string, len(bisector.testHistory))
	copy(history, bisector.testHistory)
	bisector.stateMu.RUnlock()
	for _, testID := range history {
		prefix := fmt.Sprintf("%s/results.%s-%s", bisector.bucketSubdir, server.LTMUserName, testID)
		_, err = gce.DeleteFiles(prefix)
		check.NoError(err, bisector.log, "Failed to delete file")
	}

	os.Remove(aggFile + ".tar.xz")
}

func (bisector *GitBisector) emailReport() {
	bisector.log.Info("Sending email report")
	subject := "xfstests bisector summary " + bisector.testID

	b, err := ioutil.ReadFile(bisector.resultsDir + "report")
	content := string(b)
	if !check.NoError(err, bisector.log, "Failed to read the report file") {
		content = "Unable to generate bisector summary report"
	}

	err = email.Send(subject, content, bisector.reportReceiver)
	check.NoError(err, bisector.log, "Failed to send the email")
}

// GetCommit returns the repo's head.
func (bisector *GitBisector) GetCommit() string {
	commit, err := bisector.repo.GetCommit(os.Stdout)
	check.Panic(err, bisector.log, "Failed to get commit")
	return commit
}

// Build builds the current commit for the bisector
// It returns a resultType other than DefaultResult to skip
// running tests and perform next bisect step immediately
func (bisector *GitBisector) Build() server.ResultType {
	bisector.touch()
	commit := bisector.GetCommit()
	bisector.log.WithField("commit", commit).Debug("Git bisect build")
	shortCommit := commit
	if len(shortCommit) > 8 {
		shortCommit = shortCommit[:8]
	}
	shortCommit12 := commit
	if len(shortCommit12) > 12 {
		shortCommit12 = shortCommit12[:12]
	}
	subject, subjErr := bisector.repo.GetCommitSubject(os.Stdout)
	if subjErr != nil {
		bisector.log.WithError(subjErr).Debug("Failed to get commit subject")
		subject = ""
	}
	newTestID := bisector.testID + "-" + shortCommit

	gsPath := fmt.Sprintf("gs://%s/kernels/bzImage-%s-onerun.deb", bisector.gsBucket, newTestID)

	bisector.testRequest.Options.GsKernel = gsPath
	bisector.testRequest.Options.CommitID = commit
	bisector.testRequest.ExtraOptions.TestID = newTestID
	bisector.testRequest.ExtraOptions.Requester = server.KCSBisectStep

	bisector.stateMu.Lock()
	bisector.testHistory = append(bisector.testHistory, newTestID)
	bisector.currentTestID = newTestID
	bisector.currentCommit = commit
	bisector.stepHistory = append(bisector.stepHistory, server.TestInfo{
		TestID:     newTestID,
		Commit:     shortCommit12,
		Subject:    subject,
		UpdateTime: time.Now().Format(time.Stamp),
		Status:     "building",
	})
	bisector.stateMu.Unlock()

	buildLog := bisector.logDir + newTestID + ".build"
	gsConfig := bisector.testRequest.Options.KConfig
	kConfigOpts := bisector.testRequest.Options.KConfigOpts
	kbuildOpts := bisector.testRequest.Options.KbuildOpts
	arch := bisector.testRequest.Options.Arch

	markRunning := func() {
		bisector.stateMu.Lock()
		if n := len(bisector.stepHistory); n > 0 && bisector.stepHistory[n-1].TestID == newTestID {
			bisector.stepHistory[n-1].Status = "running"
			bisector.stepHistory[n-1].UpdateTime = time.Now().Format(time.Stamp)
		}
		bisector.stateMu.Unlock()
	}

	if logging.MOCK {
		res := MockRunBuild(bisector.repo, bisector.gsBucket, gsPath, gsConfig, kConfigOpts, kbuildOpts, arch, newTestID, buildLog, bisector.log)
		if res == server.DefaultResult {
			markRunning()
		}
		return res
	}
	err := RunBuild(bisector.repo, bisector.gsBucket, gsPath, gsConfig, kConfigOpts, kbuildOpts, arch, newTestID, buildLog)
	if kcsLifecycle.IsAborting() || errors.Is(err, errKCSAborted) || errors.Is(err, check.ErrAborted) {
		panic(errKCSAborted)
	}
	if !check.NoError(err, bisector.log, "Failed to build and upload kernel, skip commit") {
		return server.Error
	}
	markRunning()
	return server.DefaultResult
}

// StartTest sends a test request to LTM
func (bisector *GitBisector) StartTest() {
	if kcsLifecycle.IsAborting() {
		panic(errKCSAborted)
	}
	if err := sendInternalRequestKCS(kcsLifecycle.AbortContext(), bisector.testRequest, bisector.log, false); err != nil {
		if kcsLifecycle.IsAborting() || errors.Is(err, context.Canceled) {
			panic(errKCSAborted)
		}
		bisector.log.WithError(err).Panic(err.Error())
	}
}

func (bisector *GitBisector) sendAbortNoticeOnce(log *logrus.Entry) {
	bisector.noticeOnce.Do(func() {
		receiver := bisectFailReceiver(bisector.testRequest.Options)
		subject := fmt.Sprintf("xfstests KCS bisect %s aborted by KCS shutdown", bisector.testID)
		body := fmt.Sprintf("Git bisection %s was aborted because the KCS server was shut down with --abort.\n", bisector.testID)
		sendAbortNotice(log, receiver, subject, body)
	})
}

func abortRemainingBisectors(log *logrus.Entry) {
	bisectorLock.Lock()
	bisectors := make([]*GitBisector, 0, len(bisectorMap))
	for _, b := range bisectorMap {
		bisectors = append(bisectors, b)
	}
	bisectorLock.Unlock()

	for _, b := range bisectors {
		b.sendAbortNoticeOnce(log)
		if b.opMu.TryLock() {
			b.Clean()
			b.opMu.Unlock()
		} else if log != nil {
			log.WithField("testID", b.testID).Warn("Bisector still busy during abort; skipping repo cleanup")
		}
	}
}

// Clean removes the repo that binds to the bisector and closes log.
// It also disables the expire monitor and removes itself from bisectorMap.
func (bisector *GitBisector) Clean() {
	bisector.cleanOnce.Do(func() {
		bisector.stateMu.Lock()
		bisector.cleaned = true
		bisector.stateMu.Unlock()

		bisectorLock.Lock()
		delete(bisectorMap, bisector.testID)
		bisectorLock.Unlock()
		notifyNewBuild()

		close(bisector.done)
		if bisector.log != nil {
			bisector.log.Debug("Git bisect clean up")
		}

		if bisector.repo != nil {
			err := bisector.repo.Delete()
			if bisector.log != nil {
				check.NoError(err, bisector.log, "Failed to clean up repo")
			}
		}

		if bisector.resultsDir != "" {
			os.RemoveAll(bisector.resultsDir)
		}
		if bisector.log != nil {
			logging.CloseLog(bisector.log)
		}
	})
}

// Exit handles bisector panic and clean up.
// It passes on the panic for error handling.
func (bisector *GitBisector) Exit() {
	if r := recover(); r != nil {
		bisector.log.Error("Bisector exits with error, clean up")
		bisector.Clean()

		panic(r)
	}
}

// Info returns structured bisector information.
func (bisector *GitBisector) Info() server.BisectorInfo {
	var result string
	if bisector.repo != nil {
		var err error
		result, err = bisector.repo.BisectLog(os.Stdout)
		if err != nil {
			result = "Bisect log not available"
		}
	} else {
		result = "Bisect log not available"
	}
	resultLines := strings.Split(result, "\n")

	bisector.stateMu.RLock()
	badCommit := bisector.badCommit
	goodCommits := make([]string, len(bisector.goodCommits))
	copy(goodCommits, bisector.goodCommits)
	currentTestID := bisector.currentTestID
	currentCommit := bisector.currentCommit
	stepsDone := bisector.stepsDone
	stepsLeft := bisector.stepsLeft
	stepsLeftKnown := bisector.stepsLeftKnown
	testsCopy := make([]server.TestInfo, len(bisector.stepHistory))
	copy(testsCopy, bisector.stepHistory)
	lastActive := bisector.lastActive
	bisector.stateMu.RUnlock()

	var stepsLeftPtr *int
	var percentPtr *int
	if stepsLeftKnown {
		sl := stepsLeft
		stepsLeftPtr = &sl
		total := stepsDone + 1 + stepsLeft
		p := (stepsDone * 100) / total
		percentPtr = &p
	} else if stepsDone == 0 {
		p := 0
		percentPtr = &p
	}

	var repoURL string
	if bisector.testRequest.Options != nil {
		repoURL = bisector.testRequest.Options.GitRepo
	}

	return server.BisectorInfo{
		ID:            bisector.testID,
		Command:       bisector.origCmd,
		Repo:          repoURL,
		BadCommit:     badCommit,
		GoodCommits:   goodCommits,
		CurrentTestID: currentTestID,
		CurrentCommit: currentCommit,
		StepsDone:     stepsDone,
		StepsLeft:     stepsLeftPtr,
		Percent:       percentPtr,
		Tests:         testsCopy,
		LastActive:    time.Since(lastActive).Round(time.Second).String(),
		Log:           resultLines,
	}
}

// CheckActive checks whether a bisector is active and clean it up when expired.
func (bisector *GitBisector) CheckActive() bool {
	bisector.stateMu.RLock()
	cleaned := bisector.cleaned
	active := bisector.activeOps > 0
	lastActive := bisector.lastActive
	bisector.stateMu.RUnlock()

	if cleaned || active || time.Since(lastActive) <= bisectorTimeout {
		return cleaned
	}

	bisector.opMu.Lock()
	defer bisector.opMu.Unlock()

	bisector.stateMu.RLock()
	cleaned = bisector.cleaned
	active = bisector.activeOps > 0
	lastActive = bisector.lastActive
	bisector.stateMu.RUnlock()

	if cleaned || active || time.Since(lastActive) <= bisectorTimeout {
		return cleaned
	}

	if bisector.log != nil {
		bisector.log.WithField(
			"lastActive", lastActive.Format(time.Stamp),
		).Warn("Bisector timeout, cleaning resources")
	}
	bisector.Clean()
	return true
}

func reserveBisectorID(testID string) bool {
	bisectorLock.Lock()
	defer bisectorLock.Unlock()
	if _, ok := bisectorMap[testID]; ok || pendingBisectors[testID] {
		return false
	}
	pendingBisectors[testID] = true
	return true
}

// HasActiveOrPendingBisectors reports whether any bisector is active or initializing.
func HasActiveOrPendingBisectors() bool {
	return ActiveOrPendingBisectorCount() > 0
}

// ActiveOrPendingBisectorCount returns the number of active and initializing bisectors.
func ActiveOrPendingBisectorCount() int {
	bisectorLock.Lock()
	defer bisectorLock.Unlock()
	return len(bisectorMap) + len(pendingBisectors)
}

/*
RunBisect performs a git bisect task.

Depending on RequestType, it either initiates a new git bisect task or steps
on an existing task using the test result. If the task finishes, it sends
a report to the user and cleans up related resources.
If the current HEAD in the request differs from the bisector, it does nothing.
If the build fails, it bisect skip the current commit.
*/
func bisectFailReceiver(opts *server.UserOptions) string {
	if opts == nil {
		return ""
	}
	if opts.ReportFailEmail != "" {
		return opts.ReportFailEmail
	}
	return opts.ReportEmail
}

func handleBisectAbort(log *logrus.Entry, testID string, bisectorPtr **GitBisector, receiver string) {
	r := recover()
	if r == nil {
		return
	}
	if !isAbortPanic(r) {
		panic(r)
	}
	log.Info("Git bisection aborted by KCS shutdown")
	if bisectorPtr != nil && *bisectorPtr != nil {
		(*bisectorPtr).sendAbortNoticeOnce(log)
		(*bisectorPtr).Clean()
		return
	}
	subject := fmt.Sprintf("xfstests KCS bisect %s aborted by KCS shutdown", testID)
	body := fmt.Sprintf("Git bisection %s was aborted because the KCS server was shut down with --abort.\n", testID)
	sendAbortNotice(log, receiver, subject, body)
}

func RunBisect(c server.TaskRequest, testID string, serverLog *logrus.Entry) {
	log := serverLog.WithField("testID", testID)
	if err := check.ValidateTestID(testID); err != nil {
		log.WithError(err).Error("Invalid testID in RunBisect")
		return
	}
	log.Info("Start git bisect task")

	logFile := logging.KCSLogDir + testID + "/run.log"
	subject := "xfstests KCS bisect failure " + testID
	var bisector *GitBisector
	defer email.ReportFailure(log, logFile, bisectFailReceiver(c.Options), subject)
	defer handleBisectAbort(log, testID, &bisector, bisectFailReceiver(c.Options))

	if kcsLifecycle.IsAborting() {
		panic(errKCSAborted)
	}

	var ok bool
	if c.ExtraOptions.Requester == server.LTMBisectStart {
		if !reserveBisectorID(testID) {
			log.Panic("Git bisector already exists")
		}
		registered := false
		defer func() {
			if !registered {
				bisectorLock.Lock()
				delete(pendingBisectors, testID)
				bisectorLock.Unlock()
			}
		}()

		var err error
		bisector, err = NewGitBisector(c, testID)
		check.Panic(err, log, "Failed to initiate git bisector")

		bisector.opMu.Lock()
		defer bisector.opMu.Unlock()
		if !bisector.beginOp() {
			log.Panic("Git bisector has already been cleaned up")
		}
		defer bisector.endOp()

		bisectorLock.Lock()
		delete(pendingBisectors, testID)
		bisectorMap[testID] = bisector
		registered = true
		bisectorLock.Unlock()
	} else {
		bisectorLock.Lock()
		bisector, ok = bisectorMap[testID]
		bisectorLock.Unlock()
		if !ok {
			log.Panic("Git bisector doesn't exist")
		}

		bisector.opMu.Lock()
		defer bisector.opMu.Unlock()
		if !bisector.beginOp() {
			log.Panic("Git bisector doesn't exist")
		}
		defer bisector.endOp()

		curCommit := bisector.GetCommit()
		if c.Options.CommitID != curCommit {
			log.WithFields(logrus.Fields{
				"request":  c.Options.CommitID,
				"bisector": curCommit,
			}).Panic("CommitID in request differs from bisector")
		}
	}

	defer bisector.Exit()
	if kcsLifecycle.IsAborting() {
		panic(errKCSAborted)
	}
	if c.ExtraOptions.Requester == server.LTMBisectStart {
		bisector.Start()
	} else {
		bisector.Step(c.ExtraOptions.TestResult)
	}

	if bisector.Finish() {
		return
	}

	if kcsLifecycle.IsAborting() {
		panic(errKCSAborted)
	}
	testResult := bisector.Build()
	for testResult != server.DefaultResult {
		if kcsLifecycle.IsAborting() {
			panic(errKCSAborted)
		}
		bisector.Step(testResult)
		if bisector.Finish() {
			return
		}
		if kcsLifecycle.IsAborting() {
			panic(errKCSAborted)
		}
		testResult = bisector.Build()
	}

	if kcsLifecycle.IsAborting() {
		panic(errKCSAborted)
	}
	bisector.StartTest()
}

// BisectorStatus returns the info for active git bisectors.
func BisectorStatus() []server.BisectorInfo {
	bisectorLock.Lock()
	bisectors := make([]*GitBisector, 0, len(bisectorMap))
	for _, v := range bisectorMap {
		bisectors = append(bisectors, v)
	}
	bisectorLock.Unlock()

	infoList := make([]server.BisectorInfo, 0, len(bisectors))
	for _, v := range bisectors {
		infoList = append(infoList, v.Info())
	}
	sort.Slice(infoList, func(i, j int) bool {
		return infoList[i].ID < infoList[j].ID
	})
	return infoList
}
