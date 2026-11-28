package main

import (
	"strings"
)

// isTestRunningStatus reports whether a GCE instance "status" metadata value
// indicates that xfstests has started running tests (as opposed to early boot,
// kexec, config fetch, or disk setup messages from gce-logger).
func isTestRunningStatus(status string) bool {
	fields := strings.Fields(status)
	if len(fields) < 4 || !strings.Contains(fields[1], "/") {
		return false
	}
	if strings.HasSuffix(fields[2], "%") {
		return true
	}
	rest := strings.Join(fields[2:], " ")
	return rest == "already run"
}
