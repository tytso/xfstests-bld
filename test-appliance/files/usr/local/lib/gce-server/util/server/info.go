package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net"
	"net/http"
	"strings"
	"time"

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
	Sharders     []SharderInfo  `json:"sharders"`
	Watchers     []WatcherInfo  `json:"watchers"`
	Bisectors    []BisectorInfo `json:"bisectors"`
	ActiveTasks  *int           `json:"active_tasks,omitempty"`
	ActiveBuilds *int           `json:"active_builds,omitempty"`
	Shutdown     *ShutdownInfo  `json:"shutdown,omitempty"`
	KCSShutdown  *ShutdownInfo  `json:"kcs_shutdown,omitempty"`
}

var (
	lookupRunningKCSAddr func(context.Context, *logrus.Entry) (string, bool, error)
	internalQueryTimeout = 30 * time.Second
)

func defaultLookupRunningKCSAddr(ctx context.Context, log *logrus.Entry) (string, bool, error) {
	active, ip, err := tryAccessKCS(ctx, log, false)
	if err != nil {
		return "", false, err
	}
	if !active {
		return "", false, nil
	}
	if ip != "" {
		return ip, true, nil
	}
	launchLock.Lock()
	err = gcp.Update()
	launchLock.Unlock()
	if err != nil {
		return "", true, fmt.Errorf("failed to update config: %w", err)
	}
	config := gcp.KCSConfig()
	if config == nil {
		return "", true, fmt.Errorf("failed to get KCS config")
	}
	ip, err = config.Get("GCE_KCS_INT_IP")
	if err != nil {
		return "", true, fmt.Errorf("failed to get ip for KCS: %w", err)
	}
	return ip, true, nil
}

func doInternalHTTP(ctx context.Context, url string, body []byte, timeout time.Duration) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tlsConfig, err := buildInternalTLSConfig(certPath, tlsServerName)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: internalDialTimeout}
	transport := &http.Transport{
		TLSClientConfig:     tlsConfig,
		DisableKeepAlives:   true,
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: internalTLSHandshakeTimeout,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		transport.CloseIdleConnections()
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, err
	}
	return resp, nil
}

// TryInternalQuery queries KCS /internal-status without launching KCS and
// without panicking on transient failures.
// Returns (status, kcsRunning, err). When KCS is not running (VM missing or
// already has shutdown_reason metadata), returns (StatusResponse{}, false, nil).
func TryInternalQuery(ctx context.Context, log *logrus.Entry) (StatusResponse, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	lookup := defaultLookupRunningKCSAddr
	if lookupRunningKCSAddr != nil {
		lookup = lookupRunningKCSAddr
	}
	ip, running, err := lookup(ctx, log)
	if err != nil {
		return StatusResponse{}, running, err
	}
	if !running {
		return StatusResponse{}, false, nil
	}

	c := TaskRequest{
		ExtraOptions: &InternalOptions{
			Requester: Query,
			Password:  password,
		},
	}
	js, err := json.Marshal(c)
	if err != nil {
		return StatusResponse{}, true, fmt.Errorf("failed to encode status query: %w", err)
	}

	url := fmt.Sprintf("https://%s/internal-status", ip)
	resp, err := doInternalHTTP(ctx, url, js, internalQueryTimeout)
	if err != nil {
		return StatusResponse{}, true, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := ioutil.ReadAll(resp.Body)
		return StatusResponse{}, true, fmt.Errorf("KCS /internal-status returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}

	var st StatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return StatusResponse{}, true, fmt.Errorf("failed to decode KCS status: %w", err)
	}
	return st, true, nil
}

// InternalQuery sends a query request from LTM to KCS.
// It returns running status from KCS if KCS is running,
// and returns empty response if it's not.
func InternalQuery(log *logrus.Entry) StatusResponse {
	log.Info("Sending status query to KCS")

	active, ip, err := tryAccessKCS(context.Background(), log, false)
	if err != nil {
		log.WithError(err).Panic("Failed to access KCS")
	}
	if !active {
		log.Info("KCS is not running, skipping query")
		return StatusResponse{}
	}
	if ip == "" {
		UpdateConfig(log)

		config := gcp.KCSConfig()
		if config == nil {
			log.Panicf("Failed to get config")
		}
		ip, err = config.Get("GCE_KCS_INT_IP")
		check.Panic(err, log, "Failed to get ip")
	}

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
