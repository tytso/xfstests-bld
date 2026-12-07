package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"thunk.org/gce-server/util/check"

	"github.com/sirupsen/logrus"
)

// ShutdownMode describes the server's current shutdown state.
type ShutdownMode string

const (
	// ShutdownNone indicates the server is running normally.
	ShutdownNone ShutdownMode = ""
	// ShutdownDrain indicates the server is draining existing work before deleting its VM.
	ShutdownDrain ShutdownMode = "drain"
	// ShutdownAbort indicates the server is aborting existing work and deleting its VM.
	ShutdownAbort ShutdownMode = "abort"
)

// ShutdownWaiting summarizes the work a shutting-down server is waiting on.
type ShutdownWaiting struct {
	Tests      int `json:"tests"`
	Bisections int `json:"bisections"`
	Builds     int `json:"builds"`
}

// ShutdownInfo describes an in-progress shutdown in /shutdown and /status responses.
type ShutdownInfo struct {
	Mode    ShutdownMode     `json:"mode"`
	Since   string           `json:"since"`
	Waiting *ShutdownWaiting `json:"waiting,omitempty"`
}

// ShutdownRequest is the JSON payload for /shutdown and /internal-shutdown.
type ShutdownRequest struct {
	Abort    bool   `json:"abort,omitempty"`
	Password string `json:"password,omitempty"`
}

// ShutdownResponse is the JSON reply returned by /shutdown and /internal-shutdown.
type ShutdownResponse struct {
	Status   bool          `json:"status"`
	Msg      string        `json:"msg"`
	Shutdown *ShutdownInfo `json:"shutdown,omitempty"`
}

// ErrShutdownUnsupported indicates a peer server predates /internal-shutdown.
var ErrShutdownUnsupported = errors.New("server does not support shutdown RPC")

// Lifecycle tracks monotonic shutdown state (Running -> Drain -> Abort) along
// with an abort cancellation context and a wake-up channel for background loops.
type Lifecycle struct {
	mu       sync.Mutex
	mode     ShutdownMode
	since    time.Time
	abortCtx context.Context
	abortFn  context.CancelFunc
	notifyCh chan struct{}
	nowFunc  func() time.Time
}

// NewLifecycle constructs a Lifecycle in the Running state.
func NewLifecycle() *Lifecycle {
	ctx, cancel := context.WithCancel(context.Background())
	return &Lifecycle{
		abortCtx: ctx,
		abortFn:  cancel,
		notifyCh: make(chan struct{}, 1),
		nowFunc:  time.Now,
	}
}

func (l *Lifecycle) now() time.Time {
	if l != nil && l.nowFunc != nil {
		return l.nowFunc()
	}
	return time.Now()
}

// Mode returns the current shutdown mode.
func (l *Lifecycle) Mode() ShutdownMode {
	if l == nil {
		return ShutdownNone
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.mode
}

// IsShuttingDown reports whether drain or abort shutdown has been requested.
func (l *Lifecycle) IsShuttingDown() bool {
	return l.Mode() != ShutdownNone
}

// IsAborting reports whether an abort shutdown is active.
func (l *Lifecycle) IsAborting() bool {
	return l.Mode() == ShutdownAbort
}

// AbortContext returns a context that is canceled as soon as the lifecycle
// enters ShutdownAbort.
func (l *Lifecycle) AbortContext() context.Context {
	if l == nil || l.abortCtx == nil {
		return context.Background()
	}
	return l.abortCtx
}

// NotifyChan returns a buffered wake-up channel signaled on state transitions
// and explicit Notify calls.
func (l *Lifecycle) NotifyChan() <-chan struct{} {
	if l == nil {
		return nil
	}
	return l.notifyCh
}

// Notify performs a non-blocking wake-up signal on NotifyChan.
func (l *Lifecycle) Notify() {
	if l == nil || l.notifyCh == nil {
		return
	}
	select {
	case l.notifyCh <- struct{}{}:
	default:
	}
}

// RequestShutdown advances the lifecycle into drain or abort mode.
// Transitions are monotonic: drain may upgrade to abort, but abort never
// downgrades to drain and repeated requests in the same mode are idempotent.
//
// Returns the resulting mode, whether a state transition occurred, and whether
// an existing drain was upgraded to abort.
func (l *Lifecycle) RequestShutdown(abort bool) (mode ShutdownMode, transitioned bool, upgraded bool) {
	l.mu.Lock()
	switch l.mode {
	case ShutdownNone:
		l.since = l.now().UTC()
		if abort {
			l.mode = ShutdownAbort
			if l.abortFn != nil {
				l.abortFn()
			}
		} else {
			l.mode = ShutdownDrain
		}
		transitioned = true
	case ShutdownDrain:
		if abort {
			l.mode = ShutdownAbort
			l.since = l.now().UTC()
			if l.abortFn != nil {
				l.abortFn()
			}
			transitioned = true
			upgraded = true
		}
	case ShutdownAbort:
		// Already aborting; never downgrade.
	}
	mode = l.mode
	l.mu.Unlock()

	if transitioned {
		l.Notify()
	}
	return mode, transitioned, upgraded
}

// Info returns a snapshot of the shutdown status, or nil if still running.
func (l *Lifecycle) Info(waiting *ShutdownWaiting) *ShutdownInfo {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.mode == ShutdownNone {
		return nil
	}
	return &ShutdownInfo{
		Mode:    l.mode,
		Since:   l.since.UTC().Format(time.RFC3339),
		Waiting: waiting,
	}
}

// ParseShutdownRequest decodes and authenticates a /shutdown or /internal-shutdown
// JSON POST body. On error it writes the HTTP error response before returning.
func ParseShutdownRequest(w http.ResponseWriter, r *http.Request, internal bool) (ShutdownRequest, error) {
	var req ShutdownRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if !errors.Is(err, io.EOF) {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				_ = SendErrorResponse(w, http.StatusRequestEntityTooLarge, "Request body too large")
				return req, err
			}
			_ = SendErrorResponse(w, http.StatusBadRequest, "Failed to parse json request")
			return req, err
		}
	}

	if internal {
		if !check.ValidPassword(req.Password, password) {
			_ = SendErrorResponse(w, http.StatusForbidden, "Login failed")
			return req, fmt.Errorf("failed to validate internal password")
		}
		req.Password = ""
	} else if req.Password != "" {
		_ = SendErrorResponse(w, http.StatusBadRequest, "password not allowed on external endpoint")
		return req, fmt.Errorf("unexpected password on external endpoint")
	}

	return req, nil
}

// ShutdownAction handles a parsed and authenticated ShutdownRequest and returns
// the HTTP status code and response payload to send.
type ShutdownAction func(req ShutdownRequest) (int, ShutdownResponse)

// ShutdownHandler builds an http.HandlerFunc for /shutdown (internal=false) or
// /internal-shutdown (internal=true).
func ShutdownHandler(serverLog *logrus.Entry, internal bool, action ShutdownAction) http.HandlerFunc {
	endpoint := "/shutdown"
	if internal {
		endpoint = "/internal-shutdown"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		log := serverLog.WithField("endpoint", endpoint)
		req, err := ParseShutdownRequest(w, r, internal)
		if !check.NoError(err, log, "Failed to parse shutdown request") {
			return
		}
		log.WithField("abort", req.Abort).Info("Received shutdown request")

		statusCode, resp := action(req)
		log.WithFields(logrus.Fields{
			"statusCode": statusCode,
			"response":   resp,
		}).Info("Sending shutdown response")
		if err := WriteJSON(w, statusCode, resp); err != nil {
			log.WithError(err).Warn("Failed to send shutdown response")
		}
	}
}
