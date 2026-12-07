package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net/http"
	"strings"
	"thunk.org/gce-server/util/check"
	"thunk.org/gce-server/util/gcp"

	"github.com/sirupsen/logrus"
)

// SharderInfo exports sharder info.
type SharderInfo struct {
	ID            string      `json:"id"`
	Command       string      `json:"command"`
	KernelVersion string      `json:"kernel_version"`
	KernelArch    string      `json:"kernel_arch"`
	NumShards     int         `json:"num_shards"`
	Percent       int         `json:"percent"`
	Result        string      `json:"test_result"`
	ShardInfo     []ShardInfo `json:"shards"`
}

func (s SharderInfo) String() string {
	info := fmt.Sprintf(
		"============SHARDER INFO %s============\nCMDLINE:\t%s\nKERNEL VERSION:\t%s\nKERNEL ARCH:\t%s\nSHARD NUM:\t%d\nTEST RESULT:\t%s\n",
		s.ID,
		s.Command,
		s.KernelVersion,
		s.KernelArch,
		s.NumShards,
		s.Result,
	)
	for _, shard := range s.ShardInfo {
		info += shard.String()
	}
	return info
}

// ShardInfo exports shard info.
type ShardInfo struct {
	ID          string `json:"id"`
	Config      string `json:"cfg"`
	Zone        string `json:"zone"`
	MachineType string `json:"machine_type,omitempty"`
	Status      string `json:"vm_status"`
	State       string `json:"state"`
	Percent     int    `json:"percent"`
	Time        string `json:"since_update"`
	Timeout     string `json:"monitor_timeout,omitempty"`
	LastAnomaly string `json:"last_anomaly,omitempty"`
	Result      string `json:"test_result"`
}

func (s ShardInfo) String() string {
	mtLine := ""
	if s.MachineType != "" {
		mtLine = fmt.Sprintf("\tMACHINE TYPE:\t%s\n", s.MachineType)
	}
	timeoutLine := ""
	if s.Timeout != "" {
		timeoutLine = fmt.Sprintf("\tMONITOR TIMEOUT:\t%s\n", s.Timeout)
	}
	anomalyLine := ""
	if s.LastAnomaly != "" {
		anomalyLine = fmt.Sprintf("\tLAST ANOMALY:\t%s\n", s.LastAnomaly)
	}
	return fmt.Sprintf(
		"------------SHARD INFO %s------------\n\tCONFIG:\t%s\n\tZONE:\t%s\n%s\tVM STATUS:\t%s\n\tSINCE LAST UPDATE:\t%s\n%s%s\tTEST STATUS:\t%s\n",
		s.ID,
		s.Config,
		s.Zone,
		mtLine,
		s.Status,
		s.Time,
		timeoutLine,
		anomalyLine,
		s.Result,
	)
}

// TestInfo stores the info about one test for watcher or bisector.
type TestInfo struct {
	TestID     string `json:"test_id"`
	Commit     string `json:"commit"`
	Subject    string `json:"subject,omitempty"`
	UpdateTime string `json:"update_time"`
	Status     string `json:"status"`
}

func (t TestInfo) String() string {
	return fmt.Sprintf(
		"[Test INFO %s]\tCOMMIT:\t%s\tUPDATE TIME:\t%s\tSTATUS:\t%s\n",
		t.TestID,
		t.Commit,
		t.UpdateTime,
		t.Status,
	)
}

// WatcherInfo exports watcher info.
type WatcherInfo struct {
	ID      string     `json:"id"`
	Command string     `json:"command"`
	Repo    string     `json:"repo"`
	Branch  string     `json:"branch"`
	HEAD    string     `json:"HEAD"`
	Tests   []TestInfo `json:"recent_tests"`
	Packs   []string   `json:"packed_tests"`
}

func (w WatcherInfo) String() string {
	info := fmt.Sprintf(
		"============WATCHER INFO %s============\nCMDLINE:\t%s\nREPO:\t%s\nBRANCH:\t%s\nHEAD:\t%s\nPACKED TESTS:\n\t%s\nRECENT TESTS:\n",
		w.ID,
		w.Command,
		w.Repo,
		w.Branch,
		w.HEAD,
		strings.Join(w.Packs, "\t\n"),
	)
	for _, test := range w.Tests {
		info += test.String()
	}
	return info
}

// BisectorInfo exports bisector info.
type BisectorInfo struct {
	ID            string     `json:"id"`
	Command       string     `json:"command"`
	Repo          string     `json:"repo"`
	BadCommit     string     `json:"bad_commit"`
	GoodCommits   []string   `json:"good_commits"`
	CurrentTestID string     `json:"current_test_id,omitempty"`
	CurrentCommit string     `json:"current_commit,omitempty"`
	StepsDone     int        `json:"steps_done"`
	StepsLeft     *int       `json:"steps_left,omitempty"`
	Percent       *int       `json:"percent,omitempty"`
	Tests         []TestInfo `json:"tests,omitempty"`
	LastActive    string     `json:"last_active"`
	Log           []string   `json:"log"`
}

func (b BisectorInfo) String() string {
	return fmt.Sprintf(
		"============BISECTOR INFO %s============\nCMDLINE:\t%s\nREPO:\t%s\nBAD COMMIT:\t%s\nGOOD COMMITS:\t%s\nSINCE LAST UPDATE:\t%s\nBISECT LOG:\n%s\n",
		b.ID,
		b.Command,
		b.Repo,
		b.BadCommit,
		strings.Join(b.GoodCommits, ", "),
		b.LastActive,
		strings.Join(b.Log, "\n"),
	)
}

// StatusResponse returns the running status to user.
type StatusResponse struct {
	Sharders    []SharderInfo  `json:"sharders"`
	Watchers    []WatcherInfo  `json:"watchers"`
	Bisectors   []BisectorInfo `json:"bisectors"`
	ActiveTasks *int           `json:"active_tasks,omitempty"`
	Shutdown    *ShutdownInfo  `json:"shutdown,omitempty"`
	KCSShutdown *ShutdownInfo  `json:"kcs_shutdown,omitempty"`
}

// InternalQuery sends a query request from LTM to KCS.
// It returns running status from KCS if KCS is running,
// and returns empty response if it's not.
func InternalQuery(log *logrus.Entry) StatusResponse {
	log.Info("Sending status query to KCS")

	active := accessKCS(log, false)
	if !active {
		log.Info("KCS is not running, skipping query")
		return StatusResponse{}
	}
	UpdateConfig(log)

	config := gcp.KCSConfig()
	if config == nil {
		log.Panicf("Failed to get config")
	}
	ip, err := config.Get("GCE_KCS_INT_IP")
	check.Panic(err, log, "Failed to get ip")

	url := fmt.Sprintf("https://%s/internal-status", ip)

	c := TaskRequest{
		ExtraOptions: &InternalOptions{
			Requester: Query,
			Password:  password,
		},
	}

	js, err := json.Marshal(c)
	check.Panic(err, log, "Failed to encode json request body")

	resp, err := sendRequest(func() (*http.Request, error) {
		return http.NewRequest(http.MethodPost, url, bytes.NewReader(js))
	}, internalKCSTimeout, log)
	check.Panic(err, log, "Failed to send request")

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, err := ioutil.ReadAll(resp.Body)
		check.Panic(err, log, "Failed to read response body")
		log.WithField("resp", string(b)).Panic("Response status is not OK")
	}

	var c1 StatusResponse

	err = json.NewDecoder(resp.Body).Decode(&c1)
	check.Panic(err, log, "Failed to parse json response")

	log.WithField("resp", c1).Debug("Received response from KCS")
	return c1
}
