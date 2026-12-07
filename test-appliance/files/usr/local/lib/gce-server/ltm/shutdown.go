package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"thunk.org/gce-server/util/check"
	"thunk.org/gce-server/util/email"
	"thunk.org/gce-server/util/gcp"
	"thunk.org/gce-server/util/server"

	"github.com/sirupsen/logrus"
	"google.golang.org/api/compute/v1"
)

type abortVMGCE interface {
	GetInstanceInfo(projID string, zone string, instance string) (*compute.Instance, error)
	SetMetadata(projID string, zone string, instance string, metadata *compute.Metadata) error
	SetDiskAutoDelete(projID string, zone string, instance string, deviceName string, autoDelete bool) error
	DeleteInstance(projID string, zone string, instance string) error
}

type ltmShutdownGCE interface {
	abortVMGCE
	Close()
}

var (
	_ ltmShutdownGCE = (*gcp.Service)(nil)
	_ abortVMGCE     = (shardGCEClient)(nil)
)

var (
	errLTMAborted = errors.New("aborted by LTM shutdown")

	ltmDrainPollInterval   = 30 * time.Second
	ltmAbortWaitTimeout    = 5 * time.Minute
	ltmKCSQueryTimeout     = 30 * time.Second
	ltmKCSShutdownTimeout  = 30 * time.Second
	ltmMetadataSettleDelay = 1 * time.Second
	ltmDeleteRetryInterval = 30 * time.Second
	ltmMaxDeleteAttempts   = 0

	ltmLifecycle        = server.NewLifecycle()
	ltmAdmissionMu      sync.Mutex
	ltmDeleting         bool
	ltmInFlightHandlers int
	ltmInFlightForwards int
	ltmWorkGen          uint64
	ltmForwardWG        sync.WaitGroup

	queryKCSStatusFunc  = server.TryInternalQuery
	sendKCSShutdownFunc = server.SendInternalShutdown
	ltmShutdownVMFunc   = ltmShutdownVM
	sendLTMEmailFunc    = email.Send

	newLTMShutdownGCE = func() (ltmShutdownGCE, error) {
		return gcp.NewService("")
	}
	getLTMProjectZone = func() (string, string, error) {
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
)

// tryAdmitLTMRequest checks whether an incoming /gce-xfstests (internal=false)
// or /internal (internal=true) request may proceed, and increments the in-flight
// handler count atomically under ltmAdmissionMu.
func tryAdmitLTMRequest(internal bool) bool {
	ltmAdmissionMu.Lock()
	defer ltmAdmissionMu.Unlock()
	if ltmDeleting {
		return false
	}
	mode := ltmLifecycle.Mode()
	if mode == server.ShutdownAbort {
		return false
	}
	if mode == server.ShutdownDrain && !internal {
		return false
	}
	ltmInFlightHandlers++
	ltmWorkGen++
	return true
}

func finishLTMRequest() {
	ltmAdmissionMu.Lock()
	if ltmInFlightHandlers > 0 {
		ltmInFlightHandlers--
	}
	ltmWorkGen++
	ltmAdmissionMu.Unlock()
	ltmLifecycle.Notify()
}

func beginLTMForward() {
	ltmAdmissionMu.Lock()
	ltmInFlightForwards++
	ltmWorkGen++
	ltmForwardWG.Add(1)
	ltmAdmissionMu.Unlock()
}

func finishLTMForward() {
	ltmAdmissionMu.Lock()
	if ltmInFlightForwards > 0 {
		ltmInFlightForwards--
	}
	ltmWorkGen++
	ltmForwardWG.Done()
	ltmAdmissionMu.Unlock()
	ltmLifecycle.Notify()
}

func noteLTMWorkChange() {
	ltmAdmissionMu.Lock()
	ltmWorkGen++
	ltmAdmissionMu.Unlock()
	ltmLifecycle.Notify()
}

func requestLTMShutdown(abort bool) (server.ShutdownMode, bool, bool) {
	ltmAdmissionMu.Lock()
	mode, transitioned, upgraded := ltmLifecycle.RequestShutdown(abort)
	ltmAdmissionMu.Unlock()
	return mode, transitioned, upgraded
}

func isLTMLocalIdleLocked() bool {
	if ltmInFlightHandlers > 0 || ltmInFlightForwards > 0 {
		return false
	}
	if hasActiveOrPendingWatchers() {
		return false
	}
	if activeOrPendingSharderCount() > 0 {
		return false
	}
	return true
}

func ltmWaitingCounts(kcsStatus server.StatusResponse) *server.ShutdownWaiting {
	ltmAdmissionMu.Lock()
	forwards := ltmInFlightForwards
	ltmAdmissionMu.Unlock()

	tests := activeOrPendingSharderCount()
	bisections := len(kcsStatus.Bisectors)
	builds := forwards
	if kcsStatus.ActiveBuilds != nil {
		builds += *kcsStatus.ActiveBuilds
	} else if kcsStatus.ActiveTasks != nil && bisections == 0 {
		builds += *kcsStatus.ActiveTasks
	}
	return &server.ShutdownWaiting{
		Tests:      tests,
		Bisections: bisections,
		Builds:     builds,
	}
}

func joinEnglish(parts []string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	case 2:
		return parts[0] + " and " + parts[1]
	default:
		return strings.Join(parts[:len(parts)-1], ", ") + ", and " + parts[len(parts)-1]
	}
}

func formatCount(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func formatLTMShutdownMsg(mode server.ShutdownMode, stoppedWatchers []string, waiting *server.ShutdownWaiting) string {
	var watcherClause string
	if len(stoppedWatchers) > 0 {
		watcherClause = fmt.Sprintf("stopped %s (%s)",
			formatCount(len(stoppedWatchers), "watcher", "watchers"),
			strings.Join(stoppedWatchers, ", "))
	}

	var workParts []string
	if waiting != nil {
		if waiting.Tests > 0 {
			workParts = append(workParts, formatCount(waiting.Tests, "test", "tests"))
		}
		if waiting.Bisections > 0 {
			workParts = append(workParts, formatCount(waiting.Bisections, "bisection", "bisections"))
		}
		if waiting.Builds > 0 {
			workParts = append(workParts, formatCount(waiting.Builds, "build", "builds"))
		}
	}

	if mode == server.ShutdownAbort {
		var details []string
		if watcherClause != "" {
			details = append(details, watcherClause)
		}
		if len(workParts) > 0 {
			details = append(details, "aborting "+joinEnglish(workParts))
		}
		if len(details) == 0 {
			return "LTM is shutting down (abort)"
		}
		return "LTM is shutting down (abort): " + strings.Join(details, "; ")
	}

	if len(workParts) == 0 {
		if watcherClause == "" {
			return "LTM is shutting down"
		}
		return "LTM is shutting down: " + watcherClause
	}
	if watcherClause == "" {
		return "LTM is draining: waiting for " + joinEnglish(workParts)
	}
	return fmt.Sprintf("LTM is draining: %s; waiting for %s", watcherClause, joinEnglish(workParts))
}

func sendLTMAbortNotice(log *logrus.Entry, receiver string, subject string, body string) {
	if receiver == "" {
		if log != nil {
			log.Info("No email receiver provided; skipping LTM abort notice")
		}
		return
	}
	if err := sendLTMEmailFunc(subject, body, receiver); err != nil && log != nil {
		log.WithError(err).Warn("Failed to send LTM abort notice email")
	}
}

func handleLTMShutdown(log *logrus.Entry, req server.ShutdownRequest) (int, server.ShutdownResponse) {
	mode, _, _ := requestLTMShutdown(req.Abort)
	stoppedWatchers := StopAllWatchers()
	if len(stoppedWatchers) > 0 && log != nil {
		log.WithField("watchers", stoppedWatchers).Info("Stopped git watchers for LTM shutdown")
	}

	qCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	kcsStatus, _, err := queryKCSStatusFunc(qCtx, log)
	cancel()
	if err != nil && log != nil {
		log.WithError(err).Warn("Failed to query KCS while building LTM shutdown response")
	}

	waiting := ltmWaitingCounts(kcsStatus)
	return http.StatusOK, server.ShutdownResponse{
		Status:   true,
		Msg:      formatLTMShutdownMsg(mode, stoppedWatchers, waiting),
		Shutdown: ltmLifecycle.Info(waiting),
	}
}

func isKCSIdleForDrain(kcsStatus server.StatusResponse, kcsRunning bool) bool {
	if !kcsRunning {
		return true
	}
	if len(kcsStatus.Bisectors) > 0 {
		return false
	}
	if kcsStatus.ActiveTasks != nil && *kcsStatus.ActiveTasks > 0 {
		return false
	}
	return true
}

func cascadeKCSShutdown(abort bool, log *logrus.Entry) {
	ctx, cancel := context.WithTimeout(context.Background(), ltmKCSShutdownTimeout)
	defer cancel()
	err := sendKCSShutdownFunc(ctx, abort, log)
	if err == nil {
		return
	}
	if errors.Is(err, server.ErrShutdownUnsupported) {
		if log != nil {
			log.Warn("KCS server does not support /internal-shutdown; leaving KCS to idle out")
		}
		return
	}
	if log != nil {
		log.WithError(err).WithField("abort", abort).Warn("Failed to cascade shutdown request to KCS")
	}
}

func tryFinishLTMDrain(instance *server.Instance, log *logrus.Entry) bool {
	ltmAdmissionMu.Lock()
	if !isLTMLocalIdleLocked() {
		ltmAdmissionMu.Unlock()
		return false
	}
	genBefore := ltmWorkGen
	ltmAdmissionMu.Unlock()

	qCtx, cancel := context.WithTimeout(context.Background(), ltmKCSQueryTimeout)
	kcsStatus, kcsRunning, err := queryKCSStatusFunc(qCtx, log)
	cancel()
	if err != nil {
		if log != nil {
			log.WithError(err).Warn("Failed to query KCS during LTM drain; will retry")
		}
		return false
	}
	if !isKCSIdleForDrain(kcsStatus, kcsRunning) {
		return false
	}

	ltmAdmissionMu.Lock()
	if !isLTMLocalIdleLocked() || ltmWorkGen != genBefore {
		ltmAdmissionMu.Unlock()
		return false
	}
	ltmDeleting = true
	ltmAdmissionMu.Unlock()

	if log != nil {
		log.Info("LTM drain complete; cascading shutdown to KCS and deleting LTM VM")
	}
	if kcsRunning {
		cascadeKCSShutdown(false, log)
	}
	ltmShutdownVMFunc(instance, "LTM shutdown requested")
	return true
}

type shardVMTarget struct {
	projID string
	zone   string
	name   string
}

func abortDeleteTestVM(gce abortVMGCE, projID, zone, name string, log *logrus.Entry) {
	if gce == nil || projID == "" || zone == "" || name == "" {
		return
	}
	if log != nil {
		log.WithFields(logrus.Fields{
			"instance": name,
			"zone":     zone,
		}).Info("Aborting and deleting test VM with all disks")
	}
	info, err := gce.GetInstanceInfo(projID, zone, name)
	if err != nil {
		if gcp.NotFound(err) {
			return
		}
		if log != nil {
			log.WithError(err).WithField("instance", name).Warn("Failed to inspect test VM before abort delete; attempting delete anyway")
		}
		if delErr := gce.DeleteInstance(projID, zone, name); delErr != nil && !gcp.NotFound(delErr) && log != nil {
			log.WithError(delErr).WithField("instance", name).Warn("Failed to delete test VM during abort")
		}
		return
	}

	if info.Metadata != nil {
		updated := false
		for _, item := range info.Metadata.Items {
			if item != nil && item.Key == "shutdown_reason" {
				val := "abort"
				item.Value = &val
				updated = true
				break
			}
		}
		if !updated {
			val := "abort"
			info.Metadata.Items = append(info.Metadata.Items, &compute.MetadataItems{
				Key:   "shutdown_reason",
				Value: &val,
			})
		}
		if err := gce.SetMetadata(projID, zone, name, info.Metadata); err != nil && !gcp.NotFound(err) && log != nil {
			log.WithError(err).WithField("instance", name).Warn("Failed to set shutdown_reason=abort metadata on test VM")
		}
	}

	enableAllDiskAutoDelete(gce, projID, zone, name, info, log)

	if err := gce.DeleteInstance(projID, zone, name); err != nil && !gcp.NotFound(err) && log != nil {
		log.WithError(err).WithField("instance", name).Warn("Failed to delete test VM during abort")
	}
}

func runLTMAbort(instance *server.Instance, log *logrus.Entry) {
	ltmAdmissionMu.Lock()
	ltmDeleting = true
	ltmAdmissionMu.Unlock()

	if log != nil {
		log.Info("LTM abort shutdown started")
	}

	// Step 1: Tell KCS to abort first so no build finishes and calls back.
	cascadeKCSShutdown(true, log)

	// Step 2: Stop any remaining watchers.
	StopAllWatchers()

	// Step 3: Snapshot active sharders and their test VMs, and mark them aborted.
	sharderLock.Lock()
	sharders := make([]*ShardScheduler, 0, len(sharderMap))
	for _, s := range sharderMap {
		sharders = append(sharders, s)
	}
	sharderLock.Unlock()

	var targets []shardVMTarget
	var waitChans []<-chan struct{}
	for _, s := range sharders {
		s.aborted.Store(true)
		if s.runStarted.Load() {
			waitChans = append(waitChans, s.ensureRunDone())
		}
		for _, shard := range s.shards {
			if shard != nil && shard.name != "" && shard.zone != "" && s.projID != "" {
				targets = append(targets, shardVMTarget{
					projID: s.projID,
					zone:   shard.zone,
					name:   shard.name,
				})
			}
		}
	}

	// Step 4: Wait up to ltmAbortWaitTimeout for running sharders and KCS forwards to return.
	allDone := make(chan struct{})
	go func() {
		for _, ch := range waitChans {
			<-ch
		}
		ltmForwardWG.Wait()
		close(allDone)
	}()

	if ltmAbortWaitTimeout > 0 {
		timer := time.NewTimer(ltmAbortWaitTimeout)
		select {
		case <-allDone:
			timer.Stop()
		case <-timer.C:
			if log != nil {
				log.Warn("Timed out waiting for LTM sharders to finish aborting; sweeping remaining test VMs")
			}
		}
	} else {
		<-allDone
	}

	// Send abort notices for any sharder that had not started Run() or timed out.
	for _, s := range sharders {
		s.sendAbortNoticeOnce()
	}

	// Step 5: Safety sweep over every recorded shard VM to make sure none remain.
	if len(targets) > 0 {
		gce, err := newLTMShutdownGCE()
		if err != nil {
			if log != nil {
				log.WithError(err).Warn("Failed to connect to GCE for final abort VM sweep")
			}
		} else {
			var sweepWG sync.WaitGroup
			for _, tgt := range targets {
				sweepWG.Add(1)
				go func(t shardVMTarget) {
					defer sweepWG.Done()
					abortDeleteTestVM(gce, t.projID, t.zone, t.name, log)
				}(tgt)
			}
			sweepWG.Wait()
			gce.Close()
		}
	}

	// Step 6: Close HTTP server and delete LTM VM with all disks.
	ltmShutdownVMFunc(instance, "LTM shutdown aborted")
}

// StartLTMShutdownManager drives drain and abort shutdown requests for LTM.
func StartLTMShutdownManager(instance *server.Instance, stop <-chan struct{}, finished chan<- struct{}) {
	defer close(finished)
	log := instance.Log()

	for {
		if !ltmLifecycle.IsShuttingDown() {
			select {
			case <-stop:
				return
			case <-ltmLifecycle.NotifyChan():
			}
			continue
		}

		if ltmLifecycle.IsAborting() {
			runLTMAbort(instance, log)
			return
		}

		if tryFinishLTMDrain(instance, log) {
			return
		}

		timer := time.NewTimer(ltmDrainPollInterval)
		select {
		case <-stop:
			timer.Stop()
			return
		case <-ltmLifecycle.NotifyChan():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func setLTMShutdownReasonMetadata(gce ltmShutdownGCE, projID, zone string, info *compute.Instance, reason string, log *logrus.Entry) {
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
	err := gce.SetMetadata(projID, zone, server.LTMServer, metadata)
	check.NoError(err, log, "Failed to set LTM VM metadata")
	if ltmMetadataSettleDelay > 0 {
		time.Sleep(ltmMetadataSettleDelay)
	}
}

func enableAllDiskAutoDelete(gce abortVMGCE, projID, zone, instance string, info *compute.Instance, log *logrus.Entry) {
	if info == nil {
		return
	}
	for _, d := range info.Disks {
		if d == nil || d.AutoDelete || d.DeviceName == "" {
			continue
		}
		if d.Type == "SCRATCH" {
			continue
		}
		err := gce.SetDiskAutoDelete(projID, zone, instance, d.DeviceName, true)
		if err != nil && log != nil {
			log.WithError(err).WithFields(logrus.Fields{
				"instance":   instance,
				"deviceName": d.DeviceName,
			}).Warn("Failed to enable auto-delete on disk before VM deletion")
		}
	}
}

func ltmShutdownVM(instance *server.Instance, reason string) {
	log := instance.Log()
	if reason == "" {
		reason = "LTM shutdown requested"
	}
	log.WithField("reason", reason).Info("Starting LTM VM shutdown")

	projID, zone, err := getLTMProjectZone()
	if !check.NoError(err, log, "Failed to get GCE project/zone config for LTM shutdown") {
		return
	}

	gce, err := newLTMShutdownGCE()
	if !check.NoError(err, log, "Failed to connect to GCE service for LTM shutdown") {
		return
	}
	defer gce.Close()

	instanceInfo, err := gce.GetInstanceInfo(projID, zone, server.LTMServer)
	if err != nil {
		if gcp.NotFound(err) {
			log.Info("LTM VM already deleted")
			instance.Shutdown()
			return
		}
		log.WithError(err).Warn("Failed to get LTM instance info; proceeding with delete")
	} else {
		setLTMShutdownReasonMetadata(gce, projID, zone, instanceInfo, reason, log)
		enableAllDiskAutoDelete(gce, projID, zone, server.LTMServer, instanceInfo, log)
	}

	instance.Shutdown()

	log.Info("Delete LTM VM")
	for attempt := 1; ; attempt++ {
		err = gce.DeleteInstance(projID, zone, server.LTMServer)
		if err == nil || gcp.NotFound(err) {
			return
		}
		log.WithError(err).WithField("attempt", attempt).Error("Failed to delete LTM VM; will retry")
		if ltmMaxDeleteAttempts > 0 && attempt >= ltmMaxDeleteAttempts {
			return
		}
		if ltmDeleteRetryInterval > 0 {
			time.Sleep(ltmDeleteRetryInterval)
		}
	}
}
