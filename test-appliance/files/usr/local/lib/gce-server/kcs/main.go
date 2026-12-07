/*
Web server endpoints for the gce-xfstests KCS (kernel compile server).

This stand-alone server handles requests to build a kernel image from the
client-side bash scripts or the LTM server. It also supports auto git bisect.
The endpoints are:

	/login - authenticates a user session, implemented in server.go

	/gce-xfstests - takes in a json POST in the form of LTMRequest, and runs the
	tests.

	/internal - handles internal requests from LTM server.

	/internal-status - handles queries for running status from LTM server.

	/shutdown - handles user shutdown requests.

	/internal-shutdown - handles internal shutdown requests from LTM server.
*/
package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"thunk.org/gce-server/util/check"
	"thunk.org/gce-server/util/mymath"
	"thunk.org/gce-server/util/server"

	"github.com/sirupsen/logrus"
)

const maxAutoTestIDTries = 5

var (
	startBuildFunc = StartBuild
	runBisectFunc  = RunBisect
	getTimeStamp   = mymath.GetTimeStamp
)

// runCompile is the endpoint for a build request.
// Sends a simple status response back to requester.
func runCompile(w http.ResponseWriter, r *http.Request, serverLog *logrus.Entry, replay *server.ReplayCache, internal bool) {
	endpoint := "/gce-xfstests"
	if internal {
		endpoint = "/internal"
	}
	log := serverLog.WithField("endpoint", endpoint)

	c, err := server.ParseTaskRequest(w, r, internal)
	if !check.NoError(err, log, "Failed to parse request") {
		return
	}
	log.WithFields(logrus.Fields{
		"requestID":    c.RequestID,
		"cmdLine":      c.CmdLine,
		"options":      c.Options,
		"extraOptions": c.ExtraOptions,
	}).Info("Received build request")

	digest, err := server.TaskRequestDigest(c)
	check.Panic(err, log, "Failed to compute request digest")

	var handle *server.ReplayHandle
	if internal {
		var rec *server.ReplayRecord
		handle, rec, err = replay.Begin(r.Context(), c.RequestID, digest)
		switch {
		case errors.Is(err, server.ErrRequestIDConflict):
			log.WithField("requestID", c.RequestID).Warn("Conflicting duplicate request_id")
			_ = server.SendErrorResponse(w, http.StatusConflict, err.Error())
			return
		case err != nil:
			log.WithField("requestID", c.RequestID).WithError(err).Warn("Duplicate request aborted while waiting")
			return
		case rec != nil:
			log.WithField("requestID", c.RequestID).Info("Replaying cached response for duplicate request_id")
			if err := server.WriteJSON(w, rec.StatusCode, rec.Response); err != nil {
				log.WithError(err).Warn("Failed to send replayed response")
			}
			return
		}
		defer handle.Abort()
	}
	c.RequestID = ""

	finish := func(status int, resp server.SimpleResponse) {
		handle.Complete(status, resp)
		if err := server.WriteJSON(w, status, resp); err != nil {
			log.WithError(err).Warn("Failed to send the response")
		}
	}

	if c.Options.ReportFailEmail == "" {
		c.Options.ReportFailEmail = c.Options.ReportEmail
	}

	response := server.SimpleResponse{
		Status: true,
	}

	if c.ExtraOptions == nil {
		var testID string
		reserved := false
		for attempt := 1; attempt <= maxAutoTestIDTries; attempt++ {
			testID = getTimeStamp()
			if err := check.ValidateTestID(testID); err != nil {
				log.WithField("testID", testID).WithError(err).Error("Invalid generated testID")
				finish(http.StatusBadRequest, server.SimpleResponse{Status: false, Msg: err.Error()})
				return
			}
			if reserveBuild(testID, digest) == buildReserved {
				reserved = true
				break
			}
			log.WithField("testID", testID).Info("Auto-generated KCS testID already building, retrying with new testID")
		}
		if !reserved {
			log.WithField("testID", testID).Error("Failed to reserve unique testID for user build")
			finish(http.StatusBadRequest, server.SimpleResponse{
				Status: false,
				Msg:    fmt.Sprintf("testID %s is already building", testID),
			})
			return
		}
		log.WithField("testID", testID).Info("User request, generating testID")
		if !TryBeginTask() {
			releaseBuild(testID)
			log.Warn("Rejecting build request while KCS is shutting down")
			_ = server.SendErrorResponse(w, http.StatusServiceUnavailable, "KCS server is shutting down")
			return
		}

		go func() {
			defer EndTask()
			defer releaseBuild(testID)
			startBuildFunc(c, testID, serverLog)
		}()
		response.TestID = testID
		response.Msg = "Building kernel for user"

	} else {
		switch c.ExtraOptions.Requester {
		case server.LTMBuild:
			testID := c.ExtraOptions.TestID
			log.WithField("testID", testID).Info("LTM build request, use existing testID")
			if err := check.ValidateTestID(testID); err != nil {
				log.WithField("testID", testID).WithError(err).Error("Invalid testID in LTM build request")
				finish(http.StatusBadRequest, server.SimpleResponse{Status: false, Msg: err.Error()})
				return
			}
			if kcsLifecycle.IsAborting() {
				log.Warn("Rejecting LTM build request while KCS is aborting")
				_ = server.SendErrorResponse(w, http.StatusServiceUnavailable, "KCS server is shutting down")
				return
			}
			switch reserveBuild(testID, digest) {
			case buildDuplicate:
				log.WithField("testID", testID).Info("Coalescing duplicate in-flight LTM build request")
				response.TestID = testID
				response.Msg = "Kernel build already in progress"
				log.WithField("response", response).Info("Sending response")
				finish(http.StatusOK, response)
				return
			case buildConflict:
				log.WithField("testID", testID).Warn("Rejecting conflicting in-flight LTM build request")
				finish(http.StatusBadRequest, server.SimpleResponse{
					Status: false,
					Msg:    fmt.Sprintf("testID %s is already building a different request", testID),
				})
				return
			}
			if !TryBeginTask() {
				releaseBuild(testID)
				log.Warn("Rejecting LTM build request while KCS is shutting down")
				_ = server.SendErrorResponse(w, http.StatusServiceUnavailable, "KCS server is shutting down")
				return
			}

			go func() {
				defer EndTask()
				defer releaseBuild(testID)
				startBuildFunc(c, testID, serverLog)
			}()
			response.TestID = testID
			response.Msg = "Building kernel for LTM"

		case server.LTMBisectStart, server.LTMBisectStep:
			testID := c.ExtraOptions.TestID
			log.WithField("testID", testID).Info("LTM bisect request, use existing testID")
			if err := check.ValidateTestID(testID); err != nil {
				log.WithField("testID", testID).WithError(err).Error("Invalid testID in LTM bisect request")
				finish(http.StatusBadRequest, server.SimpleResponse{Status: false, Msg: err.Error()})
				return
			}
			continuing := c.ExtraOptions.Requester == server.LTMBisectStep
			if !TryBeginTaskKind(continuing) {
				log.Warn("Rejecting LTM bisect request while KCS is shutting down")
				_ = server.SendErrorResponse(w, http.StatusServiceUnavailable, "KCS server is shutting down")
				return
			}

			go func() {
				defer EndTask()
				runBisectFunc(c, testID, serverLog)
			}()
			response.TestID = testID
			response.Msg = "Running git bisect task"
		default:
			log.WithField("requester", c.ExtraOptions.Requester).Error("Unrecognized internal request")
			finish(http.StatusBadRequest, server.SimpleResponse{Status: false, Msg: "Unrecognized request"})
			return
		}
	}

	log.WithField("response", response).Info("Sending response")
	finish(http.StatusOK, response)
}

// status is the endpoint for querying running status.
// It only get exposed to LTM server.
func status(w http.ResponseWriter, r *http.Request, serverLog *logrus.Entry) {
	log := serverLog.WithField("endpoint", "/internal-status")
	c, err := server.ParseTaskRequest(w, r, true)
	if !check.NoError(err, log, "Failed to parse status request") {
		return
	}
	if c.ExtraOptions.Requester != server.Query {
		log.WithField("requester", c.ExtraOptions.Requester).Error("Unrecognized internal status request")
		_ = server.SendErrorResponse(w, http.StatusBadRequest, "Unrecognized request")
		return
	}
	log.Info("generating running status info")

	active := ActiveTasksCount()
	builds := activeBuildsCount()
	response := server.StatusResponse{
		Bisectors:    BisectorStatus(),
		ActiveTasks:  &active,
		ActiveBuilds: &builds,
		Shutdown:     kcsLifecycle.Info(kcsWaitingCounts()),
	}
	log.WithField("response", response).Info("Sending response")

	err = server.SendResponse(w, r, response)
	check.Panic(err, log, "Failed to send the response")
}

func formatKCSShutdownMsg(mode server.ShutdownMode, waiting *server.ShutdownWaiting) string {
	var parts []string
	if waiting != nil {
		if waiting.Builds == 1 {
			parts = append(parts, "1 build")
		} else if waiting.Builds > 1 {
			parts = append(parts, fmt.Sprintf("%d builds", waiting.Builds))
		}
		if waiting.Bisections == 1 {
			parts = append(parts, "1 bisection")
		} else if waiting.Bisections > 1 {
			parts = append(parts, fmt.Sprintf("%d bisections", waiting.Bisections))
		}
	}
	if mode == server.ShutdownAbort {
		if len(parts) == 0 {
			return "KCS is shutting down (abort)"
		}
		return "KCS is aborting " + strings.Join(parts, " and ")
	}
	if len(parts) == 0 {
		return "KCS is shutting down"
	}
	return "KCS is draining: waiting for " + strings.Join(parts, " and ")
}

func handleKCSShutdown(req server.ShutdownRequest) (int, server.ShutdownResponse) {
	mode, _, _ := kcsLifecycle.RequestShutdown(req.Abort)
	waiting := kcsWaitingCounts()
	return http.StatusOK, server.ShutdownResponse{
		Status:   true,
		Msg:      formatKCSShutdownMsg(mode, waiting),
		Shutdown: kcsLifecycle.Info(waiting),
	}
}

func main() {
	s, err := server.New(":443", "kcs")
	if err != nil {
		panic(err)
	}
	defer s.Close()
	kcsLifecycle = s.Lifecycle()

	s.Handler().Handle("/gce-xfstests", s.LoginHandler(s.FailureHandler(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			runCompile(w, r, s.Log(), s.ReplayCache(), false)
		})))).Methods("POST")
	s.Handler().Handle("/internal", s.FailureHandler(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			runCompile(w, r, s.Log(), s.ReplayCache(), true)
		}))).Methods("POST")
	s.Handler().Handle("/internal-status", s.FailureHandler(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			status(w, r, s.Log())
		}))).Methods("POST")
	s.Handler().Handle("/shutdown", s.LoginHandler(s.FailureHandler(
		server.ShutdownHandler(s.Log(), false, handleKCSShutdown)))).Methods("POST")
	s.Handler().Handle("/internal-shutdown", s.FailureHandler(
		server.ShutdownHandler(s.Log(), true, handleKCSShutdown))).Methods("POST")

	stopTracker := make(chan struct{})
	finished := make(chan struct{})
	go StartTracker(s, stopTracker, finished)
	s.Start()
	close(stopTracker)
	<-finished
	WaitTasks()
}
