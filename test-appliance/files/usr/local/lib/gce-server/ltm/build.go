package main

import (
	"context"
	"errors"
	"fmt"

	"thunk.org/gce-server/util/check"
	"thunk.org/gce-server/util/email"
	"thunk.org/gce-server/util/logging"
	"thunk.org/gce-server/util/server"
)

var sendInternalRequestLTM = server.SendInternalRequestContext

// ForwardKCS forwards a build or git bisect start task to KCS.
// Sends failure report email to user on failures, or a short abort notice if
// interrupted by an LTM abort shutdown.
func ForwardKCS(req server.TaskRequest, testID string) error {
	if err := check.ValidateTestID(testID); err != nil {
		return fmt.Errorf("invalid testID: %w", err)
	}
	if req.ExtraOptions != nil {
		if err := check.ValidateTestID(req.ExtraOptions.TestID); err != nil {
			return fmt.Errorf("invalid extra_options.test_id: %w", err)
		}
	}

	logDir := logging.LTMLogDir + testID + "/"
	err := check.CreateDir(logDir)
	if err != nil {
		return err
	}
	logFile := logDir + "run.log"
	log := logging.InitLogger(logFile)
	defer logging.CloseLog(log)

	subject := "xfstests LTM forwarding request failure " + testID
	defer email.ReportFailure(log, logFile, req.Options.ReportFailEmail, subject)

	err = sendInternalRequestLTM(ltmLifecycle.AbortContext(), req, log, true)
	if err != nil {
		if ltmLifecycle.IsAborting() || errors.Is(err, context.Canceled) {
			log.Info("KCS request forwarding aborted by LTM shutdown")
			noticeSubj := fmt.Sprintf("xfstests LTM run %s aborted by LTM shutdown", testID)
			noticeBody := fmt.Sprintf("LTM test run %s was aborted before reaching KCS because the LTM server was shut down with --abort.\n", testID)
			sendLTMAbortNotice(log, req.Options.ReportFailEmail, noticeSubj, noticeBody)
			return nil
		}
		log.WithError(err).Panic(err.Error())
	}
	return nil
}
