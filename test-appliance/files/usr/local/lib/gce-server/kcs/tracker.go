package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"thunk.org/gce-server/util/check"
	"thunk.org/gce-server/util/email"
	"thunk.org/gce-server/util/gcp"
	"thunk.org/gce-server/util/git"
	"thunk.org/gce-server/util/logging"
	"thunk.org/gce-server/util/mymath"
	"thunk.org/gce-server/util/server"

	"github.com/sirupsen/logrus"
	"google.golang.org/api/compute/v1"
)

type kcsShutdownGCE interface {
	GetInstanceInfo(projID string, zone string, instance string) (*compute.Instance, error)
	SetMetadata(projID string, zone string, instance string, metadata *compute.Metadata) error
	SetDiskAutoDelete(projID string, zone string, instance string, deviceName string, autoDelete bool) error
	DeleteInstance(projID string, zone string, instance string) error
	Close()
}

var _ kcsShutdownGCE = (*gcp.Service)(nil)

var (
	errKCSAborted = errors.New("aborted by KCS shutdown")

	buildTimeout           = 1 * time.Hour
	drainPollInterval      = 5 * time.Second
	kcsAbortCommandGrace   = 30 * time.Second
	kcsAbortWaitTimeout    = 60 * time.Second
	kcsMetadataSettleDelay = 1 * time.Second
	kcsDeleteRetryInterval = 30 * time.Second
	kcsMaxDeleteAttempts   = 0

	newBuild  = make(chan struct{}, 1)
	buildLock sync.Mutex

	trackerMu    sync.Mutex
	activeTasks  int
	taskWG       sync.WaitGroup
	shuttingDown bool
	lastActivity = time.Now()
	kcsLifecycle = server.NewLifecycle()
	shutdownFunc = shutdownWithReason

	terminateCommandsFunc  = check.TerminateAll
	sendEmailFunc          = email.Send
	sendInternalRequestKCS = server.SendInternalRequestContext

	newKCSShutdownGCE = func() (kcsShutdownGCE, error) {
		return gcp.NewService("")
	}
	getKCSProjectZone = func() (string, string, error) {
		zone, err := gcp.GceConfig().Get("GCE_ZONE")
		if err != nil {
			return "", "", fmt.Errorf("failed to get zone config: %w", err)
		}
		projID, err := gcp.GceConfig().Get("GCE_PROJECT")
		if err != nil {
			return "", "", fmt.Errorf("failed to get project config: %w", err)
		}
		return projID, zone, nil
	}
	saveLogFunc             = saveLog
	syncAndUnmountCacheFunc = syncAndUnmountCache
)

func notifyNewBuild() {
	select {
	case newBuild <- struct{}{}:
	default:
	}
}

// TryBeginTask registers a new in-flight build or bisect task unless KCS is
// shutting down.
func TryBeginTask() bool {
	return TryBeginTaskKind(false)
}

// TryBeginTaskKind registers an in-flight build or bisect task.
// When continuing is true (a bisect step for an existing bisector), the task
// is admitted during drain shutdown, but rejected once final shutdown or abort
// has started.
func TryBeginTaskKind(continuing bool) bool {
	trackerMu.Lock()
	defer trackerMu.Unlock()
	if shuttingDown {
		return false
	}
	mode := kcsLifecycle.Mode()
	if mode == server.ShutdownAbort {
		return false
	}
	if mode == server.ShutdownDrain && !continuing {
		return false
	}
	activeTasks++
	taskWG.Add(1)
	lastActivity = time.Now()
	notifyNewBuild()
	return true
}

// EndTask marks an in-flight build or bisect task finished and refreshes
// the idle timer baseline.
func EndTask() {
	trackerMu.Lock()
	if activeTasks > 0 {
		activeTasks--
		taskWG.Done()
	}
	lastActivity = time.Now()
	trackerMu.Unlock()
	notifyNewBuild()
}

// ActiveTasksCount returns the number of currently active KCS task goroutines.
func ActiveTasksCount() int {
	trackerMu.Lock()
	defer trackerMu.Unlock()
	return activeTasks
}

func kcsWaitingCounts() *server.ShutdownWaiting {
	builds := activeBuildsCount()
	bisections := ActiveOrPendingBisectorCount()
	if builds == 0 && bisections == 0 {
		if active := ActiveTasksCount(); active > 0 {
			builds = active
		}
	}
	return &server.ShutdownWaiting{
		Builds:     builds,
		Bisections: bisections,
	}
}

// WaitTasks waits for all registered build and bisect tasks to finish.
func WaitTasks() {
	taskWG.Wait()
}

func touchBuildActivity() {
	trackerMu.Lock()
	lastActivity = time.Now()
	trackerMu.Unlock()
	notifyNewBuild()
}

func nextTrackerWait() time.Duration {
	if kcsLifecycle.IsShuttingDown() {
		return drainPollInterval
	}
	trackerMu.Lock()
	defer trackerMu.Unlock()
	if activeTasks > 0 {
		return buildTimeout
	}
	rem := buildTimeout - time.Since(lastActivity)
	if rem <= 0 {
		return buildTimeout
	}
	return rem
}

func sendAbortNotice(log *logrus.Entry, receiver string, subject string, body string) {
	if receiver == "" {
		if log != nil {
			log.Info("No email receiver provided; skipping abort notice")
		}
		return
	}
	if err := sendEmailFunc(subject, body, receiver); err != nil && log != nil {
		log.WithError(err).Warn("Failed to send KCS abort notice email")
	}
}

func isAbortPanic(r interface{}) bool {
	if kcsLifecycle.IsAborting() {
		return true
	}
	if err, ok := r.(error); ok {
		return errors.Is(err, errKCSAborted) || errors.Is(err, check.ErrAborted)
	}
	return false
}

func runKCSAbort(instance *server.Instance, log *logrus.Entry) {
	trackerMu.Lock()
	shuttingDown = true
	trackerMu.Unlock()

	log.Info("KCS abort shutdown started; terminating active commands")
	terminateCommandsFunc(kcsAbortCommandGrace)

	tasksDone := make(chan struct{})
	go func() {
		WaitTasks()
		close(tasksDone)
	}()

	if kcsAbortWaitTimeout > 0 {
		timer := time.NewTimer(kcsAbortWaitTimeout)
		select {
		case <-tasksDone:
			timer.Stop()
		case <-timer.C:
			log.Warn("Timed out waiting for KCS tasks to exit during abort")
		}
	} else {
		<-tasksDone
	}

	abortRemainingBisectors(log)
	shutdownFunc(instance, "KCS shutdown aborted")
}

func tryFinishKCSDrain(instance *server.Instance, log *logrus.Entry) bool {
	trackerMu.Lock()
	if activeTasks > 0 || HasActiveOrPendingBisectors() {
		trackerMu.Unlock()
		return false
	}
	shuttingDown = true
	trackerMu.Unlock()

	log.Info("KCS drain complete; shutting down")
	shutdownFunc(instance, "KCS shutdown requested")
	return true
}

/*
StartTracker initiates a tracker for KCS server.

If no build task received within buildTimeout and no active bisector,
tracker shuts down the server and deletes the VM. It also drives drain
shutdowns triggered via /shutdown or /internal-shutdown.
It appends a metadata to VM so that LTM would attempt to launch a new
KCS server only after the shutdown finishes.
*/
func StartTracker(instance *server.Instance, stop <-chan struct{}, finished chan<- struct{}) {
	defer close(finished)
	log := instance.Log()

	touchBuildActivity()

	for alive := true; alive; {
		if kcsLifecycle.IsAborting() {
			runKCSAbort(instance, log)
			alive = false
			break
		}
		if kcsLifecycle.IsShuttingDown() {
			if tryFinishKCSDrain(instance, log) {
				alive = false
				break
			}
		}

		timer := time.NewTimer(nextTrackerWait())
		select {
		case <-stop:
			timer.Stop()
			alive = false
		case <-kcsLifecycle.NotifyChan():
			timer.Stop()
		case <-newBuild:
			timer.Stop()
		case <-timer.C:
			if kcsLifecycle.IsShuttingDown() {
				continue
			}
			trackerMu.Lock()
			busy := activeTasks > 0 || time.Since(lastActivity) < buildTimeout
			trackerMu.Unlock()
			if busy {
				continue
			}

			log.Warnf("KCS server has been idle for %s", buildTimeout.Round(time.Minute))
			bisectors := BisectorStatus()
			log.Infof("There are %d active bisectors", len(bisectors))
			if len(bisectors) > 0 || HasActiveOrPendingBisectors() {
				log.Infof("%+v", bisectors)
				touchBuildActivity()
			} else if logging.DEBUG {
				log.Info("DEBUG mode enabled, skipping KCS auto-shutdown")
				touchBuildActivity()
			} else {
				trackerMu.Lock()
				if activeTasks > 0 || time.Since(lastActivity) < buildTimeout || HasActiveOrPendingBisectors() {
					trackerMu.Unlock()
					continue
				}
				shuttingDown = true
				trackerMu.Unlock()

				shutdownFunc(instance, "KCS keeps idle")
				alive = false
			}
		}
	}
}

// RunBuild builds the kernel and upload the kernel image.
// It signals the server tracker to reset the timeout timer.
func RunBuild(repo *git.Repository, gsBucket string, gsPath string, gsConfig string, kConfigOpts string, kbuildOpts string, arch string, testID string, buildLog string) error {
	if err := check.ValidateTestID(testID); err != nil {
		return fmt.Errorf("invalid testID: %w", err)
	}
	buildLock.Lock()
	defer buildLock.Unlock()
	if kcsLifecycle.IsAborting() {
		return errKCSAborted
	}
	touchBuildActivity()
	defer touchBuildActivity()

	file, err := os.Create(buildLog)
	if err != nil {
		return err
	}
	defer file.Close()
	err = repo.BuildUpload(gsBucket, gsPath, gsConfig, arch, kConfigOpts, kbuildOpts, file)

	return err
}

func isKCSCacheDisk(d *compute.AttachedDisk) bool {
	if d == nil || d.Boot {
		return false
	}
	if d.DeviceName == "kcs-cache" {
		return true
	}
	return strings.HasSuffix(d.Source, "/kcs-cache-disk")
}

func ensureCacheDiskPreserved(gce kcsShutdownGCE, projID, zone string, info *compute.Instance, log *logrus.Entry) error {
	if info == nil {
		return nil
	}
	for _, d := range info.Disks {
		if !isKCSCacheDisk(d) || !d.AutoDelete {
			continue
		}
		if d.DeviceName == "" {
			return fmt.Errorf("KCS cache disk %q has auto-delete enabled and empty deviceName", d.Source)
		}
		log.WithField("deviceName", d.DeviceName).Warn("KCS cache disk has auto-delete enabled; disabling before VM deletion")
		if err := gce.SetDiskAutoDelete(projID, zone, server.KCSServer, d.DeviceName, false); err != nil {
			return fmt.Errorf("failed to disable auto-delete on cache disk %q: %w", d.DeviceName, err)
		}
	}
	return nil
}

func setKCSShutdownReasonMetadata(gce kcsShutdownGCE, projID, zone string, info *compute.Instance, reason string, log *logrus.Entry) {
	if info == nil || info.Metadata == nil {
		return
	}
	metadata := info.Metadata
	updated := false
	for _, item := range metadata.Items {
		if item != nil && item.Key == "shutdown_reason" {
			val := reason
			item.Value = &val
			updated = true
			break
		}
	}
	if !updated {
		val := reason
		metadata.Items = append(metadata.Items, &compute.MetadataItems{
			Key:   "shutdown_reason",
			Value: &val,
		})
	}
	err := gce.SetMetadata(projID, zone, server.KCSServer, metadata)
	check.NoError(err, log, "Failed to set VM metadata")
	if kcsMetadataSettleDelay > 0 {
		time.Sleep(kcsMetadataSettleDelay)
	}
}

func syncAndUnmountCache(log *logrus.Entry) {
	log.Info("Syncing and unmounting /cache")
	if err := exec.Command("sync").Run(); err != nil {
		log.WithError(err).Warn("Failed to sync filesystems before KCS shutdown")
	}
	if out, err := exec.Command("umount", "/cache").CombinedOutput(); err != nil {
		log.WithError(err).WithField("output", strings.TrimSpace(string(out))).Warn("Failed to unmount /cache before KCS shutdown")
	}
}

func shutdownWithReason(instance *server.Instance, reason string) {
	log := instance.Log()
	if reason == "" {
		reason = "KCS keeps idle"
	}
	log.WithField("reason", reason).Info("Starting KCS VM shutdown")

	projID, zone, err := getKCSProjectZone()
	if !check.NoError(err, log, "Failed to get GCE project/zone config for KCS shutdown") {
		return
	}

	gce, err := newKCSShutdownGCE()
	if !check.NoError(err, log, "Failed to connect to GCE service for KCS shutdown") {
		return
	}
	defer gce.Close()

	instanceInfo, err := gce.GetInstanceInfo(projID, zone, server.KCSServer)
	if err != nil {
		if gcp.NotFound(err) {
			log.Info("KCS VM already deleted")
			instance.Shutdown()
			return
		}
		log.WithError(err).Error("Failed to get KCS instance info; refusing to delete VM")
		return
	}

	setKCSShutdownReasonMetadata(gce, projID, zone, instanceInfo, reason, log)
	saveLogFunc(log)
	syncAndUnmountCacheFunc(log)

	// Re-read the instance to ensure the cache PD has auto-delete disabled
	// right before closing the server and deleting the VM.
	instanceInfo, err = gce.GetInstanceInfo(projID, zone, server.KCSServer)
	if err != nil {
		if gcp.NotFound(err) {
			log.Info("KCS VM already deleted")
			instance.Shutdown()
			return
		}
		log.WithError(err).Error("Failed to verify KCS cache disk before deletion; staying up")
		return
	}
	if err := ensureCacheDiskPreserved(gce, projID, zone, instanceInfo, log); err != nil {
		log.WithError(err).Error("Refusing to delete KCS VM to protect cache disk; staying up")
		return
	}

	instance.Shutdown()

	log.Info("Delete KCS VM")
	for attempt := 1; ; attempt++ {
		err = gce.DeleteInstance(projID, zone, server.KCSServer)
		if err == nil || gcp.NotFound(err) {
			return
		}
		log.WithError(err).WithField("attempt", attempt).Error("Failed to delete KCS VM; will retry")
		if kcsMaxDeleteAttempts > 0 && attempt >= kcsMaxDeleteAttempts {
			return
		}
		if kcsDeleteRetryInterval > 0 {
			time.Sleep(kcsDeleteRetryInterval)
		}
	}
}

func saveLog(log *logrus.Entry) {
	log.Info("Save KCS server log to cache disk")

	timestamp := mymath.GetTimeStamp()
	err := check.CreateDir(logging.KCSCachedDir)
	if !check.NoError(err, log, "Failed to create dir") {
		return
	}
	logging.Sync(log)
	cmd := exec.Command("tar", "-cf", logging.KCSCachedDir+timestamp+".tar", "-C", logging.LogDir, ".")
	cmdLog := log.WithField("cmd", cmd.Args)
	w := cmdLog.Writer()
	defer w.Close()
	cmd.Dir = check.RootDir
	cmd.Stdout = w
	cmd.Stderr = w
	err = cmd.Run()
	check.NoError(err, log, "Failed to create log tarball")
}
