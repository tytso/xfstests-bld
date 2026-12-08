/*
Package server implements server functions shared by LTM and KCS.

Files included in this package:

	server.go: 	Web servers interface and handlers, and functions to send requests.
	info.go: 	Construct human-friendly status info for multiple modules.
*/
package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"thunk.org/gce-server/util/check"
	"thunk.org/gce-server/util/gcp"
	"thunk.org/gce-server/util/logging"
	"thunk.org/gce-server/util/parser"

	"github.com/gorilla/mux"
	"github.com/gorilla/securecookie"
	"github.com/gorilla/sessions"
	"github.com/sirupsen/logrus"
	"google.golang.org/api/compute/v1"
)

const (
	// LTMUserName defines user name for test instance and result file names.
	LTMUserName = "ltm"
	// LTMServer defines the instance name for LTM server
	LTMServer = "xfstests-ltm"
	// KCSServer defines the instance name for KCS server
	KCSServer = "xfstests-kcs"
	// file paths for certificates and keys
	secretPath      = "/etc/lighttpd/server.pem"
	sessionsKeyPath = "/usr/local/lib/gce-server/.sessions_secret_key"

	shutdownTimeout     = 30 * time.Second
	maxRequestBodyBytes = 4 << 20

	loggerPath = "/usr/local/lib/gce-logger"
)

// RequestType defines the type of a json request.
type RequestType int

const (
	// DefaultRequest indicates RequestType is not set in the json request.
	DefaultRequest RequestType = iota
	// LTMBuild indicates a build request from LTM to KCS.
	LTMBuild
	// LTMBisectStart indicates a bisect start request from LTM to KCS.
	LTMBisectStart
	// LTMBisectStep indicates a bisect step request from LTM to KCS.
	LTMBisectStep
	// KCSTest indicates a test request from KCS to LTM.
	KCSTest
	// KCSBisectStep indicates a bisect step request from KCS to LTM.
	KCSBisectStep
	// Query indicates a running status query request.
	Query
)

func (r RequestType) String() string {
	names := [...]string{
		"default",
		"LTM-build",
		"LTM-bisectStart",
		"LTM-bisectStep",
		"KCS-test",
		"KCS-bisectStep",
		"query",
	}
	if r < 0 || int(r) >= len(names) {
		return fmt.Sprintf("RequestType(%d)", r)
	}
	return names[r]
}

// ResultType defines the result state of a test.
type ResultType int

const (
	// DefaultResult indicates ResultType is not set in the json request.
	DefaultResult ResultType = iota
	// Pass indicates all test passed.
	Pass
	// Fail indicates at least one failed test.
	Fail
	// Hang indicates a hanging kernel during a test.
	Hang
	// Crash indicates a crashed kernel despite a successful test VM launch.
	Crash
	// Error indicates something unexpected happened so skip this commit.
	Error
)

func (r ResultType) String() string {
	names := [...]string{
		"default",
		"pass",
		"fail",
		"hang",
		"crash",
		"error",
	}
	if r < 0 || int(r) >= len(names) {
		return fmt.Sprintf("ResultType(%d)", r)
	}
	return names[r]
}

const (
	launchInterval = 2 * time.Minute
	maxAttempts    = 10
)

var (
	internalKCSTimeout          = 5 * time.Minute
	internalLTMTimeout          = 5 * time.Minute
	internalRetryInterval       = 1 * time.Minute
	internalDialTimeout         = 10 * time.Second
	internalTLSHandshakeTimeout = 10 * time.Second
	internalMaxAttempts         = 10

	errPeerCertVerification = errors.New("peer certificate verification failed")

	resolveKCSAddr func(*logrus.Entry) string
	resolveLTMAddr func(*logrus.Entry) string
)

func defaultResolveKCSAddrContext(ctx context.Context, log *logrus.Entry) (string, error) {
	if err := accessKCSContext(ctx, log, true); err != nil {
		return "", err
	}
	UpdateConfig(log)
	config := gcp.KCSConfig()
	if config == nil {
		return "", fmt.Errorf("failed to get KCS config")
	}
	ip, err := config.Get("GCE_KCS_INT_IP")
	if err != nil {
		return "", fmt.Errorf("failed to get ip for KCS: %w", err)
	}
	return ip, nil
}

func defaultResolveLTMAddr(log *logrus.Entry) (string, error) {
	if gcp.LTMConfig() == nil {
		fetchLTMConfig(log)
	}
	config := gcp.LTMConfig()
	if config == nil {
		return "", fmt.Errorf("failed to get LTM config")
	}
	ip, err := config.Get("GCE_LTM_INT_IP")
	if err != nil {
		return "", fmt.Errorf("failed to get ip for LTM: %w", err)
	}
	return ip, nil
}

// UserOptions contains configs user sends to LTM or KCS.
type UserOptions struct {
	NoRegionShard   bool   `json:"no_region_shard"`
	MaxShards       *int   `json:"max_shards,omitempty"`
	BucketSubdir    string `json:"bucket_subdir"`
	GsKernel        string `json:"gs_kernel"`
	ReportEmail     string `json:"report_email"`
	ReportFailEmail string `json:"report_fail_email"`
	JunitEmail      string `json:"junit_email"`
	CommitID        string `json:"commit_id"`
	GitRepo         string `json:"git_repo"`
	BranchName      string `json:"branch_name"`
	WatchSkipInitial bool   `json:"watch_skip_initial"`
	UnWatch         string `json:"unwatch"`
	BadCommit       string `json:"bad_commit"`
	GoodCommit      string `json:"good_commit"`
	KConfig         string `json:"kconfig"`
	KConfigOpts     string `json:"kconfig_opts"`
	KbuildOpts      string `json:"kbuild_opts"`
	Arch             string `json:"arch"`
	MonitorTimeout   string `json:"monitor_timeout"`
	StallGate        string `json:"stall_gate,omitempty"`
	NoPerTestTimeout bool     `json:"no_per_test_timeout,omitempty"`
	TestRunID        string   `json:"test_run_id"`
	TestList         []string `json:"test_list,omitempty"`
}

// InternalOptions contains configs used by LTM and KCS internally.
type InternalOptions struct {
	TestID     string      `json:"test_id"`
	Requester  RequestType `json:"requester"`
	TestResult ResultType  `json:"test_result"`
	Password   string      `json:"password"`
}

// LoginRequest contains a password for user authentication.
type LoginRequest struct {
	Password string `json:"password"`
}

// TaskRequest contains the full cmd from user in base 64 and some configs.
// LTM and KCS could add an additional field ExtraOptions when talks.
type TaskRequest struct {
	RequestID    string           `json:"request_id,omitempty"`
	CmdLine      string           `json:"orig_cmdline"`
	Options      *UserOptions     `json:"options"`
	ExtraOptions *InternalOptions `json:"extra_options"`
}

// SimpleResponse returns whether a web request succeeds along with a message.
type SimpleResponse struct {
	Status   bool   `json:"status"`
	TestID   string `json:"testID"`
	Msg      string `json:"msg"`
	Replayed bool   `json:"replayed,omitempty"`
}

// Instance implements an https server with encrypted sessions and log.
type Instance struct {
	httpServer *http.Server
	addr       string
	name       string
	router     *mux.Router

	store       *sessions.CookieStore
	replayCache *ReplayCache
	lifecycle   *Lifecycle
	log         *logrus.Entry
}

// server maintained secrets and mutex to avoid race conditions.
// also, path to cert file, path must be genereated at runtime
var (
	key           []byte
	password      string
	launchLock    sync.Mutex
	certPath      string
	tlsServerName string
)

func loadOrCreateSessionKey(path string) ([]byte, error) {
	if check.FileExists(path) {
		buf, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if len(buf) == 0 {
			return nil, fmt.Errorf("session key file is empty")
		}
		_ = os.Chmod(path, 0600)
		return buf, nil
	}
	generated := securecookie.GenerateRandomKey(32)
	if len(generated) == 0 {
		return nil, fmt.Errorf("failed to generate session key")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(generated); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return generated, nil
}

func init() {
	if testing.Testing() && !check.FileExists(sessionsKeyPath) &&
		gcp.LTMConfig() == nil && gcp.KCSConfig() == nil {
		key = securecookie.GenerateRandomKey(32)
		password = "test-password"
		tlsServerName = "a.test-project.gce-xfstests"
		return
	}

	var err error
	key, err = loadOrCreateSessionKey(sessionsKeyPath)
	if err != nil {
		panic("Failed to initialize session key file: " + err.Error())
	}

	if ltmCfg := gcp.LTMConfig(); ltmCfg != nil {
		password, err = ltmCfg.Get("GCE_LTM_PWD")

	} else if kcsCfg := gcp.KCSConfig(); kcsCfg != nil {
		password, err = kcsCfg.Get("GCE_KCS_PWD")
	} else {
		panic("Failed to find config file")
	}
	if err != nil || password == "" {
		panic("Failed to load non-empty server password")
	}

	projID, err := gcp.GceConfig().Get("GCE_PROJECT")
	if err != nil || projID == "" {
		panic("Failed to get project config in init()")
	}

	certPath = "/root/xfstests_bld/run-fstests/.gce_xfstests_cert_" + projID + ".pem"
	tlsServerName = "a." + strings.ReplaceAll(projID, ":", "-") + ".gce-xfstests"
}

// New sets up a new https server.
func New(addr string, name string) (*Instance, error) {
	log := logging.InitLogger(logging.ServerLogPath)
	log.Info("Initiating server")

	router := mux.NewRouter()
	store := sessions.NewCookieStore(key)
	store.Options.HttpOnly = true
	store.Options.Secure = true
	store.Options.SameSite = http.SameSiteStrictMode

	server := &Instance{
		httpServer: &http.Server{
			Addr:    addr,
			Handler: router,
		},
		name:        name,
		addr:        addr,
		router:      router,
		store:       store,
		replayCache: NewReplayCache(defaultReplayTTL, defaultReplayMaxEntries),
		lifecycle:   NewLifecycle(),
		log:         log,
	}

	server.router.HandleFunc("/", server.Index).Methods("GET")
	server.router.HandleFunc("/login", server.Login).Methods("POST")

	return server, nil
}

// Handler returns the handler for the https server.
func (server *Instance) Handler() *mux.Router {
	return server.router
}

// Log returns the log for the https server.
func (server *Instance) Log() *logrus.Entry {
	return server.log
}

// ReplayCache returns the server's internal request replay cache.
func (server *Instance) ReplayCache() *ReplayCache {
	return server.replayCache
}

// Lifecycle returns the server's shutdown lifecycle coordinator.
func (server *Instance) Lifecycle() *Lifecycle {
	return server.lifecycle
}

// Close closes the server's log file handle.
func (server *Instance) Close() {
	if server.log != nil {
		logging.CloseLog(server.log)
	}
}

// Start launches the server. Custom endpoints shuold be registered already.
func (server *Instance) Start() {
	launchMsg := fmt.Sprintf("Started %s server", server.name)
	server.log.Info(launchMsg)

	err := exec.Command(loggerPath, "--force", launchMsg).Run()
	if err != nil {
		server.log.WithError(err).Error("Failed log startup message")
	}

	err = server.httpServer.ListenAndServeTLS(certPath, secretPath)

	if err != http.ErrServerClosed {
		server.log.WithError(err).Error("Server stopped unexpectedly")
		server.Shutdown()
	} else {
		server.log.WithError(err).Info("Server stopped")
	}
}

// Shutdown closes the web service gracefully
func (server *Instance) Shutdown() {
	if server.httpServer == nil {
		return
	}
	server.log.Info("Shut down http server")
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err := server.httpServer.Shutdown(ctx)
	check.NoError(err, server.log, "Failed to shut down server gracefully")
}

// Index handles the root endpoint.
func (server *Instance) Index(w http.ResponseWriter, r *http.Request) {
	log := server.log.WithField("endpoint", "/")
	log.Info("Request received, returning index contents")
	log.Info("Returning index contents")
	w.Header().Set("Content-Type", "text/plain")
	w.Write([]byte("index page"))
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst interface{}) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			_ = SendErrorResponse(w, http.StatusRequestEntityTooLarge, "Request body too large")
			return err
		}
		_ = SendErrorResponse(w, http.StatusBadRequest, "Failed to parse json request")
		return err
	}
	return nil
}

// Login handles the login reguest (not used for now).
func (server *Instance) Login(w http.ResponseWriter, r *http.Request) {
	log := server.log.WithField("endpoint", "/login")
	log.Info("Request received")
	var c LoginRequest
	err := decodeJSONBody(w, r, &c)
	if !check.NoError(err, log, "Failed to parse json request") {
		return
	}

	session, err := server.store.Get(r, "single-session")
	if !check.NoError(err, log, "Failed to retrieve user session") {
		_ = SendErrorResponse(w, http.StatusInternalServerError, "Failed to retrieve user session")
		return
	}

	if !check.ValidPassword(c.Password, password) {
		log.Error("Wrong password")
		_ = SendErrorResponse(w, http.StatusForbidden, "Wrong password")
		return
	}

	session.Values["pwd"] = c.Password
	err = session.Save(r, w)
	if !check.NoError(err, log, "Failed to save user session") {
		_ = SendErrorResponse(w, http.StatusInternalServerError, "Failed to save user session")
		return
	}

	stat := SimpleResponse{
		Status: true,
		Msg:    "login succeeded",
	}
	log.WithField("response", stat).Info("Login succeeded")

	js, _ := json.Marshal(stat)
	w.Header().Set("Content-Type", "application/json")
	w.Write(js)
}

// LoginHandler validates the user session and passes over to the next handler.
func (server *Instance) LoginHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log := server.log.WithField("endpoint", "UserLoginHandler")

		session, err := server.store.Get(r, "single-session")
		if !check.NoError(err, log, "Failed to retrieve user session") {
			_ = SendErrorResponse(w, http.StatusInternalServerError, "Failed to retrieve user session")
			return
		}

		if pwd, ok := session.Values["pwd"].(string); !ok || !check.ValidPassword(pwd, password) {
			log.Error("password validation failed")
			_ = SendErrorResponse(w, http.StatusForbidden, "Login failed")
			return
		}

		log.Info("password validation succeeded")
		next.ServeHTTP(w, r)
	})
}

// FailureHandler handles panic and send error back to client
func (server *Instance) FailureHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			log := server.log.WithField("endpoint", "FailureHandler")

			if re := recover(); re != nil {
				log.Error("Failed to handle request, get stack trace")
				log.Error(string(debug.Stack()))
				msg := "unknown panic"
				switch s := re.(type) {
				case string:
					msg = s
				case error:
					msg = s.Error()
				case *logrus.Entry:
					msg = s.Message
				}

				log.WithField("msg", msg).Info("Sending back error message")
				_ = SendErrorResponse(w, http.StatusInternalServerError, msg)
			}
		}()

		next.ServeHTTP(w, r)
	})
}

// ParseTaskRequest parses the request into a TaskRequest struct.
// When internal is true, ExtraOptions must be present with a valid server
// password. When internal is false, the caller is authenticated via
// LoginHandler and ExtraOptions must be nil.
func ParseTaskRequest(w http.ResponseWriter, r *http.Request, internal bool) (TaskRequest, error) {
	var c TaskRequest
	if err := decodeJSONBody(w, r, &c); err != nil {
		return c, err
	}

	if c.Options == nil {
		c.Options = &UserOptions{}
	}

	if internal {
		if c.ExtraOptions == nil || !check.ValidPassword(c.ExtraOptions.Password, password) {
			_ = SendErrorResponse(w, http.StatusForbidden, "Login failed")
			return c, fmt.Errorf("failed to validate internal password")
		}
		c.ExtraOptions.Password = ""
	} else if c.ExtraOptions != nil {
		_ = SendErrorResponse(w, http.StatusBadRequest, "extra_options not allowed on external endpoint")
		return c, fmt.Errorf("unexpected extra_options on external endpoint")
	}

	if c.RequestID != "" {
		if err := check.ValidateRequestID(c.RequestID); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid request_id: %v", err))
			return c, err
		}
	}

	if c.Options.TestRunID != "" {
		if err := check.ValidateTestID(c.Options.TestRunID); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid test_run_id: %v", err))
			return c, err
		}
	}

	if c.Options.GitRepo != "" {
		if err := check.ValidateGitRepoURL(c.Options.GitRepo); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid git_repo: %v", err))
			return c, err
		}
	}

	if c.Options.CommitID != "" {
		if err := check.ValidateGitRef(c.Options.CommitID); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid commit_id: %v", err))
			return c, err
		}
	}

	if c.Options.BranchName != "" {
		if err := check.ValidateGitBranch(c.Options.BranchName); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid branch_name: %v", err))
			return c, err
		}
	}

	if c.Options.BadCommit != "" {
		if err := check.ValidateGitRef(c.Options.BadCommit); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid bad_commit: %v", err))
			return c, err
		}
	}

	if c.Options.GoodCommit != "" {
		for _, rev := range strings.Split(c.Options.GoodCommit, "|") {
			if err := check.ValidateGitRef(rev); err != nil {
				_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid good_commit: %v", err))
				return c, err
			}
		}
	}

	if c.Options.BucketSubdir != "" {
		if err := check.ValidateBucketSubdir(c.Options.BucketSubdir); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid bucket_subdir: %v", err))
			return c, err
		}
	}

	if c.Options.GsKernel != "" {
		if err := check.ValidateGSURI(c.Options.GsKernel); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid gs_kernel: %v", err))
			return c, err
		}
	}

	if c.Options.KConfig != "" {
		if err := check.ValidateGSURI(c.Options.KConfig); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid kconfig: %v", err))
			return c, err
		}
	}

	if c.Options.ReportEmail != "" {
		if err := check.ValidateEmailList(c.Options.ReportEmail); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid report_email: %v", err))
			return c, err
		}
	}

	if c.Options.ReportFailEmail != "" {
		if err := check.ValidateEmailList(c.Options.ReportFailEmail); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid report_fail_email: %v", err))
			return c, err
		}
	}

	if c.Options.JunitEmail != "" {
		if err := check.ValidateEmailList(c.Options.JunitEmail); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid junit_email: %v", err))
			return c, err
		}
	}

	if c.Options.Arch != "" {
		if err := check.ValidateArch(c.Options.Arch); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid arch: %v", err))
			return c, err
		}
	}

	if c.Options.MaxShards != nil {
		if err := check.ValidateMaxShards(*c.Options.MaxShards); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid max_shards: %v", err))
			return c, err
		}
	}

	if c.Options.MonitorTimeout != "" {
		if _, err := check.ValidateMonitorTimeout(c.Options.MonitorTimeout); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid monitor_timeout: %v", err))
			return c, err
		}
	}

	if c.Options.StallGate != "" {
		if _, err := check.ValidateStallGate(c.Options.StallGate); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid stall_gate: %v", err))
			return c, err
		}
	}

	if c.Options.KConfigOpts != "" {
		if err := check.ValidateBuildOpts(c.Options.KConfigOpts); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid kconfig_opts: %v", err))
			return c, err
		}
	}

	if c.Options.KbuildOpts != "" {
		if err := check.ValidateBuildOpts(c.Options.KbuildOpts); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid kbuild_opts: %v", err))
			return c, err
		}
	}

	if len(c.Options.TestList) > 0 {
		if err := check.ValidateTestList(c.Options.TestList); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid test_list: %v", err))
			return c, err
		}
	}

	if c.CmdLine != "" {
		origCmd, err := parser.DecodeCmd(c.CmdLine)
		if err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid orig_cmdline: %v", err))
			return c, err
		}
		if err := parser.ValidateCmdLine(origCmd); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid orig_cmdline: %v", err))
			return c, err
		}
		if parser.HasTestListOption(origCmd) && len(c.Options.TestList) == 0 {
			err := fmt.Errorf("--test-list specified in orig_cmdline but test_list option is empty")
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid test_list: %v", err))
			return c, err
		}
	}

	if c.ExtraOptions != nil && c.ExtraOptions.Requester != Query {
		if err := check.ValidateTestID(c.ExtraOptions.TestID); err != nil {
			_ = SendErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid test_id: %v", err))
			return c, err
		}
	}

	return c, nil
}

// WriteJSON encodes resp as JSON and writes statusCode and the body to w.
func WriteJSON(w http.ResponseWriter, statusCode int, resp interface{}) error {
	js, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_, err = w.Write(js)
	return err
}

// SendResponse sends a formatted response back to the requester.
func SendResponse(w http.ResponseWriter, r *http.Request, resp interface{}) error {
	js, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	_, err = w.Write(js)
	if err != nil {
		return err
	}

	return nil
}

// SendErrorResponse sends a JSON SimpleResponse error with the given HTTP status code.
func SendErrorResponse(w http.ResponseWriter, statusCode int, msg string) error {
	js, err := json.Marshal(SimpleResponse{
		Status: false,
		Msg:    msg,
	})
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_, err = w.Write(js)
	return err
}

// SendInternalRequest sends a task request between LTM and KCS.
// The request is from LTM to KCS if toKCS is true.
// Append a password field for internal request validation.
func SendInternalRequest(c TaskRequest, log *logrus.Entry, toKCS bool) {
	if err := SendInternalRequestContext(context.Background(), c, log, toKCS); err != nil {
		log.WithError(err).Panic(err.Error())
	}
}

// SendInternalRequestContext sends a task request between LTM and KCS,
// honoring ctx cancellation for retries, dial/HTTP calls, and KCS startup waits.
func SendInternalRequestContext(ctx context.Context, c TaskRequest, log *logrus.Entry, toKCS bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	receiver := "KCS"
	if !toKCS {
		receiver = "LTM"
	}
	log.Info("Sending request to " + receiver)

	if c.ExtraOptions == nil {
		return fmt.Errorf("no internal option fields set in the request")
	}
	if c.ExtraOptions.Requester != Query {
		if err := check.ValidateTestID(c.ExtraOptions.TestID); err != nil {
			return fmt.Errorf("invalid testID in internal request: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	reqID, err := GenerateRequestID()
	if err != nil {
		return fmt.Errorf("failed to generate request_id: %w", err)
	}
	c.RequestID = reqID

	extraCopy := *c.ExtraOptions
	extraCopy.Password = ""
	c.ExtraOptions = &extraCopy

	log.WithFields(logrus.Fields{
		"requestID":    c.RequestID,
		"cmdLine":      c.CmdLine,
		"options":      c.Options,
		"extraOptions": c.ExtraOptions,
	}).Info("Sending request")

	extraCopy.Password = password

	js, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("failed to encode json request body: %w", err)
	}

	var newReq func() (*http.Request, error)
	timeout := internalLTMTimeout
	if toKCS {
		timeout = internalKCSTimeout
		newReq = func() (*http.Request, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var addr string
			if resolveKCSAddr != nil {
				addr = resolveKCSAddr(log)
			} else {
				var err error
				addr, err = defaultResolveKCSAddrContext(ctx, log)
				if err != nil {
					return nil, err
				}
			}
			url := fmt.Sprintf("https://%s/internal", addr)
			return http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(js))
		}
	} else {
		var addr string
		if resolveLTMAddr != nil {
			addr = resolveLTMAddr(log)
		} else {
			var err error
			addr, err = defaultResolveLTMAddr(log)
			if err != nil {
				return err
			}
		}
		url := fmt.Sprintf("https://%s/internal", addr)
		newReq = func() (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(js))
		}
	}

	resp, err := sendRequest(newReq, timeout, log)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, err := ioutil.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("failed to read response body: %w", err)
		}
		log.WithField("resp", string(b)).Error("Response status is not OK")
		return fmt.Errorf("response status is not OK (%d): %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}

	var c1 SimpleResponse

	if err := json.NewDecoder(resp.Body).Decode(&c1); err != nil {
		return fmt.Errorf("failed to parse json response: %w", err)
	}

	log.WithField("resp", c1).Debug("Received response from " + receiver)
	if c1.Replayed {
		log.WithFields(logrus.Fields{
			"requestID": c.RequestID,
			"replayed":  true,
			"testID":    c1.TestID,
		}).Info("Received replayed response from " + receiver)
	}

	if !c1.Status {
		return fmt.Errorf("request failed with message from %s: %s", receiver, c1.Msg)
	}
	return nil
}

func buildInternalTLSConfig(certFile string, serverName string) (*tls.Config, error) {
	if serverName == "" {
		return nil, fmt.Errorf("TLS server name must not be empty")
	}
	pemBytes, err := os.ReadFile(certFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read server certificate %s: %w", certFile, err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("no PEM certificate found in %s", certFile)
	}
	expectedCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse server certificate: %w", err)
	}
	now := time.Now()
	if now.Before(expectedCert.NotBefore) {
		return nil, fmt.Errorf("server certificate is not yet valid (notBefore=%s)", expectedCert.NotBefore.UTC().Format(time.RFC3339))
	}
	if now.After(expectedCert.NotAfter) {
		return nil, fmt.Errorf("server certificate has expired (notAfter=%s)", expectedCert.NotAfter.UTC().Format(time.RFC3339))
	}

	pool := x509.NewCertPool()
	pool.AddCert(expectedCert)
	expectedRaw := append([]byte(nil), expectedCert.Raw...)

	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
		ServerName: serverName,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 || !bytes.Equal(rawCerts[0], expectedRaw) {
				return fmt.Errorf("%w: peer certificate does not match pinned project certificate", errPeerCertVerification)
			}
			peerCert, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return fmt.Errorf("%w: %w", errPeerCertVerification, err)
			}
			checkNow := time.Now()
			if checkNow.Before(peerCert.NotBefore) || checkNow.After(peerCert.NotAfter) {
				return fmt.Errorf("%w: peer certificate outside validity window", errPeerCertVerification)
			}
			return nil
		},
	}, nil
}

func isNonRetryableError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, errPeerCertVerification) {
		return true
	}
	var certVerifyErr *tls.CertificateVerificationError
	return errors.As(err, &certVerifyErr)
}

func sendStaticRequest(req *http.Request, timeout time.Duration, log *logrus.Entry) (*http.Response, error) {
	if req.Body != nil && req.GetBody == nil {
		return nil, fmt.Errorf("request body is not replayable")
	}
	return sendRequest(func() (*http.Request, error) {
		attemptReq := req.Clone(req.Context())
		if req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			attemptReq.Body = body
		}
		return attemptReq, nil
	}, timeout, log)
}

func sendRequest(newReq func() (*http.Request, error), timeout time.Duration, log *logrus.Entry) (*http.Response, error) {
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
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	attempts := internalMaxAttempts
	if attempts < 1 {
		attempts = 1
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		attemptReq, err := newReq()
		if err != nil {
			return nil, err
		}
		if attemptReq == nil {
			return nil, fmt.Errorf("request builder returned nil request")
		}
		ctx := attemptReq.Context()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("failed after %d attempt(s): %w", attempt, ctx.Err())
		}
		attemptReq.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(attemptReq)
		if err == nil {
			if resp.StatusCode == http.StatusServiceUnavailable && attempt < attempts {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
				_ = resp.Body.Close()
				if log != nil {
					log.WithFields(logrus.Fields{
						"attempt":     attempt,
						"maxAttempts": attempts,
						"statusCode":  resp.StatusCode,
					}).Warn("Internal request received 503 Service Unavailable, retrying")
				}
				timer := time.NewTimer(internalRetryInterval)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, fmt.Errorf("failed after %d attempt(s): %w", attempt, ctx.Err())
				case <-timer.C:
				}
				continue
			}
			return resp, nil
		}
		lastErr = err
		if isNonRetryableError(err) || ctx.Err() != nil {
			return nil, fmt.Errorf("failed after %d attempt(s): %w", attempt, err)
		}
		if log != nil {
			log.WithFields(logrus.Fields{
				"attempt":     attempt,
				"maxAttempts": attempts,
			}).WithError(err).Warn("Internal request attempt failed")
		}
		if attempt < attempts {
			timer := time.NewTimer(internalRetryInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, fmt.Errorf("failed after %d attempt(s): %w", attempt, ctx.Err())
			case <-timer.C:
			}
		}
	}

	return nil, fmt.Errorf("failed after %d attempt(s): %w", attempts, lastErr)
}

type kcsInstanceLookupClient interface {
	GetInstanceInfo(projID, zone, instance string) (*compute.Instance, error)
	Close()
}

var (
	newKCSGCEClient = func() (kcsInstanceLookupClient, error) {
		return gcp.NewService("")
	}
	kcsProjectZoneFunc = func() (string, string, error) {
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
	launchKCSFunc = runLaunchKCS
)

/*
accessKCS attempts to get access to the KCS and return whether VM is up.

if launch is true, it attempts to launch KCS if it's not running.
KCS is assumed to be always launched by LTM instead of user.
It checks KCS's metadata to ensure it's not in the process of shutting down.
*/
func accessKCS(log *logrus.Entry, launch bool) bool {
	active, _, err := tryAccessKCS(context.Background(), log, launch)
	if err != nil {
		log.WithError(err).Panic("Failed to access KCS")
	}
	return active
}

func accessKCSContext(ctx context.Context, log *logrus.Entry, launch bool) error {
	active, _, err := tryAccessKCS(ctx, log, launch)
	if err != nil {
		return err
	}
	if launch && !active {
		return fmt.Errorf("failed to launch KCS")
	}
	return nil
}

func instanceInternalIP(info *compute.Instance) string {
	if info == nil {
		return ""
	}
	for _, nic := range info.NetworkInterfaces {
		if nic != nil && nic.NetworkIP != "" {
			return nic.NetworkIP
		}
	}
	return ""
}

func tryAccessKCS(ctx context.Context, log *logrus.Entry, launch bool) (bool, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if log == nil {
		log = logrus.NewEntry(logrus.StandardLogger())
	}
	log.WithField("launch", launch).Debug("Checking KCS server status")

	projID, zone, err := kcsProjectZoneFunc()
	if err != nil {
		return false, "", err
	}

	gce, err := newKCSGCEClient()
	if err != nil {
		return false, "", fmt.Errorf("failed to connect to GCE service: %w", err)
	}
	defer gce.Close()

	for attempts := maxAttempts; attempts > 0; attempts-- {
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		instanceInfo, err := gce.GetInstanceInfo(projID, zone, KCSServer)
		if err != nil {
			if gcp.NotFound(err) {
				if launch {
					log.Info("KCS is not running, launching it")
					launchKCSFunc(log)
					return true, "", nil
				}
				log.Info("KCS is not running")
				return false, "", nil
			}
			return false, "", fmt.Errorf("failed to get KCS instance info: %w", err)
		}

		active := true
		if instanceInfo.Status != "RUNNING" {
			active = false
		} else if instanceInfo.Metadata != nil {
			for _, metaData := range instanceInfo.Metadata.Items {
				if metaData != nil && metaData.Key == "shutdown_reason" {
					active = false
					break
				}
			}
		}
		if active {
			log.Info("KCS is running")
			if launch && gcp.KCSConfig() == nil {
				launchKCSFunc(log)
			}
			return true, instanceInternalIP(instanceInfo), nil
		} else if !launch {
			log.WithField("status", instanceInfo.Status).Info("KCS is not active")
			return false, "", nil
		}
		log.WithField("attemptsLeft", attempts).Warn("Wait for KCS to shut down before re-launching it")
		timer := time.NewTimer(launchInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, "", ctx.Err()
		case <-timer.C:
		}
	}
	return false, "", fmt.Errorf("failed to launch KCS")
}

// UpdateConfig reloads GCP/LTM/KCS config files while serialized with
// launch-kcs and launch-ltm operations.
func UpdateConfig(log *logrus.Entry) {
	launchLock.Lock()
	defer launchLock.Unlock()
	err := gcp.Update()
	check.Panic(err, log, "Failed to update config")
}

func isAlreadyExistsOutput(output string, expected string) bool {
	return strings.Contains(output, expected)
}

func runLaunchKCS(log *logrus.Entry) {
	launchLock.Lock()
	defer launchLock.Unlock()

	cmd := exec.Command("gce-xfstests", "launch-kcs")
	cmdLog := log.WithField("cmd", cmd.String())
	w := cmdLog.Writer()
	defer w.Close()
	output, err := check.LimitedOutput(cmd, check.RootDir, check.EmptyEnv, w)
	if err != nil && !isAlreadyExistsOutput(output, "The KCS instance already exists!") {
		cmdLog.WithField("output", output).WithError(err).Panic(
			"Failed to launch KCS")
	}
	err = gcp.Update()
	check.Panic(err, log, "Failed to update config")
}

// fetchLTMConfig attempts to generate .ltm_instance config file
// since LTM should always be running.
func fetchLTMConfig(log *logrus.Entry) {
	launchLock.Lock()
	defer launchLock.Unlock()
	if gcp.LTMConfig() != nil {
		return
	}
	log.Info("Fetching LTM config file")

	cmd := exec.Command("gce-xfstests", "launch-ltm")
	cmdLog := log.WithField("cmd", cmd.String())
	w := cmdLog.Writer()
	defer w.Close()
	output, err := check.LimitedOutput(cmd, check.RootDir, check.EmptyEnv, w)
	if err != nil && !isAlreadyExistsOutput(output, "The LTM instance already exists!") {
		cmdLog.WithField("output", output).WithError(err).Panic(
			"Failed to fetch LTM config file")
	}
	err = gcp.Update()
	check.Panic(err, log, "Failed to update config")
}
