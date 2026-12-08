package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
)

func TestLifecycleTransitions(t *testing.T) {
	l := NewLifecycle()
	t1 := time.Date(2026, 12, 7, 21, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)
	now := t1
	l.nowFunc = func() time.Time { return now }

	if l.Mode() != ShutdownNone || l.IsShuttingDown() || l.IsAborting() {
		t.Fatalf("initial state = %q, want running", l.Mode())
	}
	if l.Info(nil) != nil {
		t.Fatalf("initial Info() = %+v, want nil", l.Info(nil))
	}
	if l.AbortContext().Err() != nil {
		t.Fatalf("AbortContext canceled before abort: %v", l.AbortContext().Err())
	}

	// Running -> Drain.
	mode, trans, upg := l.RequestShutdown(false)
	if mode != ShutdownDrain || !trans || upg {
		t.Fatalf("RequestShutdown(false) = (%q, %v, %v), want (drain, true, false)", mode, trans, upg)
	}
	if !l.IsShuttingDown() || l.IsAborting() {
		t.Fatalf("expected draining, got shuttingDown=%v aborting=%v", l.IsShuttingDown(), l.IsAborting())
	}
	if l.AbortContext().Err() != nil {
		t.Fatalf("AbortContext canceled during drain: %v", l.AbortContext().Err())
	}
	select {
	case <-l.NotifyChan():
	default:
		t.Fatal("expected NotifyChan to be signaled on Running -> Drain")
	}

	waiting := &ShutdownWaiting{Tests: 2, Bisections: 1, Builds: 0}
	info := l.Info(waiting)
	if info == nil || info.Mode != ShutdownDrain || info.Since != "2026-12-07T21:00:00Z" || info.Waiting != waiting {
		t.Fatalf("unexpected Info during drain: %+v", info)
	}

	// Repeated Drain is idempotent and does not update since or signal.
	now = t2
	mode, trans, upg = l.RequestShutdown(false)
	if mode != ShutdownDrain || trans || upg {
		t.Fatalf("repeated drain = (%q, %v, %v), want (drain, false, false)", mode, trans, upg)
	}
	select {
	case <-l.NotifyChan():
		t.Fatal("unexpected NotifyChan signal on idempotent drain")
	default:
	}
	if got := l.Info(nil).Since; got != "2026-12-07T21:00:00Z" {
		t.Fatalf("since changed on repeated drain: %q", got)
	}

	// Drain -> Abort upgrades, cancels AbortContext, updates since, and signals.
	mode, trans, upg = l.RequestShutdown(true)
	if mode != ShutdownAbort || !trans || !upg {
		t.Fatalf("upgrade to abort = (%q, %v, %v), want (abort, true, true)", mode, trans, upg)
	}
	if !l.IsShuttingDown() || !l.IsAborting() {
		t.Fatalf("expected aborting, got shuttingDown=%v aborting=%v", l.IsShuttingDown(), l.IsAborting())
	}
	select {
	case <-l.AbortContext().Done():
	default:
		t.Fatal("AbortContext not canceled on upgrade to abort")
	}
	select {
	case <-l.NotifyChan():
	default:
		t.Fatal("expected NotifyChan to be signaled on Drain -> Abort")
	}
	if got := l.Info(nil).Since; got != "2026-12-07T21:05:00Z" {
		t.Fatalf("since = %q after abort upgrade, want 2026-12-07T21:05:00Z", got)
	}

	// Abort never downgrades to Drain and ignores duplicate Abort.
	for _, abort := range []bool{false, true} {
		mode, trans, upg = l.RequestShutdown(abort)
		if mode != ShutdownAbort || trans || upg {
			t.Fatalf("RequestShutdown(%v) while aborting = (%q, %v, %v), want (abort, false, false)", abort, mode, trans, upg)
		}
	}

	// Direct Running -> Abort.
	l2 := NewLifecycle()
	mode, trans, upg = l2.RequestShutdown(true)
	if mode != ShutdownAbort || !trans || upg {
		t.Fatalf("direct abort = (%q, %v, %v), want (abort, true, false)", mode, trans, upg)
	}
	if l2.AbortContext().Err() == nil {
		t.Fatal("AbortContext not canceled on direct abort")
	}
}

func TestLifecycleConcurrentAccess(t *testing.T) {
	l := NewLifecycle()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		abort := i%2 == 1
		wg.Add(1)
		go func() {
			defer wg.Done()
			l.RequestShutdown(abort)
			_ = l.Mode()
			_ = l.IsShuttingDown()
			_ = l.IsAborting()
			_ = l.Info(&ShutdownWaiting{Tests: 1})
			l.Notify()
		}()
	}
	wg.Wait()
	if !l.IsAborting() {
		t.Fatalf("expected aborting after concurrent drain+abort, got %q", l.Mode())
	}
}

func TestShutdownHandlerExternalAndInternal(t *testing.T) {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	log := logrus.NewEntry(logger)

	var seenReq ShutdownRequest
	var called bool
	action := func(req ShutdownRequest) (int, ShutdownResponse) {
		called = true
		seenReq = req
		mode := ShutdownDrain
		if req.Abort {
			mode = ShutdownAbort
		}
		return http.StatusOK, ShutdownResponse{
			Status: true,
			Msg:    "accepted",
			Shutdown: &ShutdownInfo{
				Mode:    mode,
				Since:   "2026-12-07T21:00:00Z",
				Waiting: &ShutdownWaiting{Tests: 1, Bisections: 0, Builds: 2},
			},
		}
	}

	extHandler := ShutdownHandler(log, false, action)
	intHandler := ShutdownHandler(log, true, action)

	// External: empty body defaults abort=false.
	called = false
	rec := httptest.NewRecorder()
	extHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/shutdown", nil))
	if rec.Code != http.StatusOK || !called || seenReq.Abort {
		t.Fatalf("empty external body: code=%d called=%v req=%+v body=%s", rec.Code, called, seenReq, rec.Body.String())
	}

	// External: {"abort": true}.
	called = false
	rec = httptest.NewRecorder()
	extHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/shutdown", strings.NewReader(`{"abort":true}`)))
	if rec.Code != http.StatusOK || !called || !seenReq.Abort {
		t.Fatalf("abort external body: code=%d called=%v req=%+v", rec.Code, called, seenReq)
	}
	var resp ShutdownResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !resp.Status || resp.Shutdown == nil || resp.Shutdown.Mode != ShutdownAbort || resp.Shutdown.Waiting.Builds != 2 {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// External: password field rejected with 400.
	called = false
	rec = httptest.NewRecorder()
	extHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/shutdown", strings.NewReader(`{"password":"test-password"}`)))
	if rec.Code != http.StatusBadRequest || called {
		t.Fatalf("external with password: code=%d called=%v, want 400/false", rec.Code, called)
	}

	// External: malformed JSON rejected with 400.
	called = false
	rec = httptest.NewRecorder()
	extHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/shutdown", strings.NewReader(`{bad`)))
	if rec.Code != http.StatusBadRequest || called {
		t.Fatalf("malformed json: code=%d called=%v, want 400/false", rec.Code, called)
	}

	// External: oversized valid JSON body rejected with 413.
	called = false
	big := append([]byte(`{"x":"`), bytes.Repeat([]byte("a"), maxRequestBodyBytes+10)...)
	big = append(big, []byte(`"}`)...)
	rec = httptest.NewRecorder()
	extHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/shutdown", bytes.NewReader(big)))
	if rec.Code != http.StatusRequestEntityTooLarge || called {
		t.Fatalf("oversized body: code=%d called=%v, want 413/false", rec.Code, called)
	}

	// Internal: missing or wrong password rejected with 403.
	for _, body := range []string{"", `{}`, `{"password":"wrong"}`} {
		called = false
		rec = httptest.NewRecorder()
		intHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal-shutdown", strings.NewReader(body)))
		if rec.Code != http.StatusForbidden || called {
			t.Fatalf("internal auth failure for %q: code=%d called=%v, want 403/false", body, rec.Code, called)
		}
	}

	// Internal: valid password accepted and stripped before action sees req.
	called = false
	rec = httptest.NewRecorder()
	intHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal-shutdown",
		strings.NewReader(`{"abort":true,"password":"`+password+`"}`)))
	if rec.Code != http.StatusOK || !called || !seenReq.Abort || seenReq.Password != "" {
		t.Fatalf("valid internal request: code=%d called=%v req=%+v", rec.Code, called, seenReq)
	}
}

func TestShutdownEndpointWithLoginHandler(t *testing.T) {
	inst, err := New("127.0.0.1:0", "test")
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer inst.Close()

	if inst.Lifecycle() == nil {
		t.Fatal("expected New() to initialize Lifecycle")
	}

	inst.Handler().Handle("/shutdown", inst.LoginHandler(inst.FailureHandler(
		ShutdownHandler(inst.Log(), false, func(req ShutdownRequest) (int, ShutdownResponse) {
			inst.Lifecycle().RequestShutdown(req.Abort)
			return http.StatusOK, ShutdownResponse{
				Status:   true,
				Msg:      "shutting down",
				Shutdown: inst.Lifecycle().Info(&ShutdownWaiting{}),
			}
		})))).Methods("POST")

	// Unauthenticated POST /shutdown is rejected with 403.
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/shutdown", strings.NewReader(`{}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated /shutdown status = %d, want 403", rec.Code)
	}

	// Login to obtain session cookie.
	loginRec := httptest.NewRecorder()
	loginBody, _ := json.Marshal(LoginRequest{Password: password})
	inst.Handler().ServeHTTP(loginRec, httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(loginBody)))
	if loginRec.Code != http.StatusOK {
		t.Fatalf("/login status = %d, want 200", loginRec.Code)
	}
	cookies := loginRec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie from /login")
	}

	// Authenticated POST /shutdown succeeds and advances Lifecycle.
	sdReq := httptest.NewRequest(http.MethodPost, "/shutdown", strings.NewReader(`{"abort":false}`))
	for _, c := range cookies {
		sdReq.AddCookie(c)
	}
	sdRec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(sdRec, sdReq)
	if sdRec.Code != http.StatusOK {
		t.Fatalf("authenticated /shutdown status = %d, body=%s", sdRec.Code, sdRec.Body.String())
	}
	if inst.Lifecycle().Mode() != ShutdownDrain {
		t.Fatalf("lifecycle mode = %q, want drain", inst.Lifecycle().Mode())
	}
}

func TestStatusResponseShutdownAndActiveTasksJSON(t *testing.T) {
	// ActiveTasks == nil is omitted; Shutdown / KCSShutdown nil are omitted.
	empty := StatusResponse{}
	b, err := json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "active_tasks") || strings.Contains(string(b), "shutdown") {
		t.Fatalf("unexpected optional fields in empty StatusResponse: %s", string(b))
	}

	// ActiveTasks pointing to 0 is preserved.
	zero := 0
	withZero := StatusResponse{
		ActiveTasks: &zero,
		Shutdown: &ShutdownInfo{
			Mode:    ShutdownDrain,
			Since:   "2026-12-07T21:00:00Z",
			Waiting: &ShutdownWaiting{Tests: 0, Bisections: 1, Builds: 0},
		},
		KCSShutdown: &ShutdownInfo{
			Mode:  ShutdownDrain,
			Since: "2026-12-07T21:01:00Z",
		},
	}
	b, err = json.Marshal(withZero)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"active_tasks":0`) {
		t.Fatalf("expected active_tasks:0 in %s", string(b))
	}
	var decoded StatusResponse
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ActiveTasks == nil || *decoded.ActiveTasks != 0 {
		t.Fatalf("decoded ActiveTasks = %v, want 0", decoded.ActiveTasks)
	}
	if decoded.Shutdown == nil || decoded.Shutdown.Waiting == nil || decoded.Shutdown.Waiting.Bisections != 1 {
		t.Fatalf("decoded Shutdown = %+v", decoded.Shutdown)
	}
	if decoded.KCSShutdown == nil || decoded.KCSShutdown.Mode != ShutdownDrain {
		t.Fatalf("decoded KCSShutdown = %+v", decoded.KCSShutdown)
	}
}

func TestSendInternalRequestContextCancelsRetries(t *testing.T) {
	saveSendRequestGlobals(t)
	now := time.Now()
	validCertFile, validPair := generateTestCertFiles(t,
		now.Add(-time.Hour), now.Add(24*time.Hour),
		[]string{"*.test-project.gce-xfstests"},
	)
	certPath = validCertFile
	tlsServerName = "a.test-project.gce-xfstests"
	internalLTMTimeout = 5 * time.Second
	internalRetryInterval = 30 * time.Second
	internalMaxAttempts = 5

	var hits atomic.Int32
	firstHit := make(chan struct{})
	srvURL, _ := startScriptedHTTPSServer(t, validPair, func(_ int, raw net.Conn) (net.Conn, bool) {
		return raw, true
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(firstHit)
		}
		_ = SendErrorResponse(w, http.StatusServiceUnavailable, "shutting down")
	}))
	addr := strings.TrimPrefix(srvURL, "https://")
	resolveLTMAddr = func(*logrus.Entry) string { return addr }

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	log := logrus.NewEntry(logger)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- SendInternalRequestContext(ctx, TaskRequest{
			ExtraOptions: &InternalOptions{
				TestID:    "test-cancel-1",
				Requester: KCSTest,
			},
		}, log, false)
	}()

	<-firstHit
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("SendInternalRequestContext err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SendInternalRequestContext did not stop retrying when context was canceled")
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
}

func TestTryInternalQueryAndSendInternalShutdown(t *testing.T) {
	saveSendRequestGlobals(t)
	origLookup := lookupRunningKCSAddr
	origRetry := internalShutdownRetryInterval
	t.Cleanup(func() {
		lookupRunningKCSAddr = origLookup
		internalShutdownRetryInterval = origRetry
	})
	internalShutdownRetryInterval = 10 * time.Millisecond

	now := time.Now()
	validCertFile, validPair := generateTestCertFiles(t,
		now.Add(-time.Hour), now.Add(24*time.Hour),
		[]string{"*.test-project.gce-xfstests"},
	)
	certPath = validCertFile
	tlsServerName = "a.test-project.gce-xfstests"

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	log := logrus.NewEntry(logger)

	// KCS not running -> no error, running=false.
	lookupRunningKCSAddr = func(context.Context, *logrus.Entry) (string, bool, error) {
		return "", false, nil
	}
	st, running, err := TryInternalQuery(context.Background(), log)
	if err != nil || running || len(st.Bisectors) != 0 {
		t.Fatalf("TryInternalQuery(not running) = (%+v, %v, %v)", st, running, err)
	}
	if err := SendInternalShutdown(context.Background(), true, log); err != nil {
		t.Fatalf("SendInternalShutdown(not running) = %v, want nil", err)
	}

	// KCS running: test /internal-status and /internal-shutdown (200 and 404/405).
	var shutdownStatus atomic.Int32
	shutdownStatus.Store(http.StatusOK)
	var gotAbort atomic.Bool
	srvURL, _ := startScriptedHTTPSServer(t, validPair, func(_ int, raw net.Conn) (net.Conn, bool) {
		return raw, true
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal-status":
			req, err := ParseTaskRequest(w, r, true)
			if err != nil || req.ExtraOptions.Requester != Query {
				return
			}
			active := 2
			builds := 1
			_ = WriteJSON(w, http.StatusOK, StatusResponse{
				ActiveTasks:  &active,
				ActiveBuilds: &builds,
				Shutdown:     &ShutdownInfo{Mode: ShutdownDrain, Since: "2026-12-07T21:00:00Z"},
			})
		case "/internal-shutdown":
			code := int(shutdownStatus.Load())
			if code != http.StatusOK {
				http.Error(w, "not found", code)
				return
			}
			ShutdownHandler(log, true, func(req ShutdownRequest) (int, ShutdownResponse) {
				gotAbort.Store(req.Abort)
				return http.StatusOK, ShutdownResponse{Status: true, Msg: "ok"}
			}).ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	addr := strings.TrimPrefix(srvURL, "https://")
	lookupRunningKCSAddr = func(context.Context, *logrus.Entry) (string, bool, error) {
		return addr, true, nil
	}

	st, running, err = TryInternalQuery(context.Background(), log)
	if err != nil || !running {
		t.Fatalf("TryInternalQuery(running) = (%+v, %v, %v)", st, running, err)
	}
	if st.ActiveTasks == nil || *st.ActiveTasks != 2 || st.ActiveBuilds == nil || *st.ActiveBuilds != 1 {
		t.Fatalf("unexpected KCS status counts: %+v", st)
	}
	if st.Shutdown == nil || st.Shutdown.Mode != ShutdownDrain {
		t.Fatalf("unexpected KCS shutdown info: %+v", st.Shutdown)
	}

	if err := SendInternalShutdown(context.Background(), true, log); err != nil {
		t.Fatalf("SendInternalShutdown(200) = %v, want nil", err)
	}
	if !gotAbort.Load() {
		t.Fatal("expected abort=true to be sent to KCS")
	}

	for _, code := range []int32{http.StatusNotFound, http.StatusMethodNotAllowed} {
		shutdownStatus.Store(code)
		if err := SendInternalShutdown(context.Background(), false, log); !errors.Is(err, ErrShutdownUnsupported) {
			t.Fatalf("SendInternalShutdown(%d) = %v, want ErrShutdownUnsupported", code, err)
		}
	}
}

type fakeKCSGCEClient struct {
	info *compute.Instance
	err  error
}

func (f *fakeKCSGCEClient) GetInstanceInfo(projID, zone, instance string) (*compute.Instance, error) {
	return f.info, f.err
}

func (f *fakeKCSGCEClient) Close() {}

func TestTryAccessKCSProbeDoesNotLogOrLaunch(t *testing.T) {
	origClient := newKCSGCEClient
	origProjZone := kcsProjectZoneFunc
	origLaunch := launchKCSFunc
	t.Cleanup(func() {
		newKCSGCEClient = origClient
		kcsProjectZoneFunc = origProjZone
		launchKCSFunc = origLaunch
	})

	kcsProjectZoneFunc = func() (string, string, error) {
		return "test-proj", "us-central1-c", nil
	}

	var launchCalls atomic.Int32
	launchKCSFunc = func(*logrus.Entry) {
		launchCalls.Add(1)
	}

	var buf bytes.Buffer
	logger := logrus.New()
	logger.SetOutput(&buf)
	logger.SetLevel(logrus.InfoLevel)
	log := logrus.NewEntry(logger)

	// 1. KCS missing with launch=false -> no "Launching KCS server", no launch call.
	newKCSGCEClient = func() (kcsInstanceLookupClient, error) {
		return &fakeKCSGCEClient{err: &googleapi.Error{Code: http.StatusNotFound}}, nil
	}
	ip, running, err := defaultLookupRunningKCSAddr(context.Background(), log)
	if err != nil || running || ip != "" {
		t.Fatalf("defaultLookupRunningKCSAddr(missing) = (%q, %v, %v), want (\"\", false, nil)", ip, running, err)
	}
	if launchCalls.Load() != 0 {
		t.Fatalf("launchKCSFunc called %d times when missing with launch=false", launchCalls.Load())
	}
	if strings.Contains(buf.String(), "Launching KCS") {
		t.Fatalf("probe logged misleading launch message: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "KCS is not running") {
		t.Fatalf("expected 'KCS is not running' in log, got: %s", buf.String())
	}

	// 2. KCS RUNNING with no .kcs_instance file (gcp.KCSConfig() == nil) and launch=false
	// must NOT call launchKCSFunc and must return the live internal IP directly.
	buf.Reset()
	newKCSGCEClient = func() (kcsInstanceLookupClient, error) {
		return &fakeKCSGCEClient{
			info: &compute.Instance{
				Status: "RUNNING",
				NetworkInterfaces: []*compute.NetworkInterface{
					{NetworkIP: "10.128.0.42"},
				},
			},
		}, nil
	}
	ip, running, err = defaultLookupRunningKCSAddr(context.Background(), log)
	if err != nil || !running || ip != "10.128.0.42" {
		t.Fatalf("defaultLookupRunningKCSAddr(running) = (%q, %v, %v), want (\"10.128.0.42\", true, nil)", ip, running, err)
	}
	if launchCalls.Load() != 0 {
		t.Fatalf("launchKCSFunc called %d times when running with launch=false", launchCalls.Load())
	}
	if strings.Contains(buf.String(), "Launching KCS") {
		t.Fatalf("probe logged misleading launch message: %s", buf.String())
	}

	// 3. KCS RUNNING but shutting down (shutdown_reason metadata) with launch=false -> not active.
	buf.Reset()
	reason := "KCS shutdown requested"
	newKCSGCEClient = func() (kcsInstanceLookupClient, error) {
		return &fakeKCSGCEClient{
			info: &compute.Instance{
				Status: "RUNNING",
				Metadata: &compute.Metadata{
					Items: []*compute.MetadataItems{
						{Key: "shutdown_reason", Value: &reason},
					},
				},
				NetworkInterfaces: []*compute.NetworkInterface{
					{NetworkIP: "10.128.0.42"},
				},
			},
		}, nil
	}
	ip, running, err = defaultLookupRunningKCSAddr(context.Background(), log)
	if err != nil || running || ip != "" {
		t.Fatalf("defaultLookupRunningKCSAddr(shutting down) = (%q, %v, %v), want (\"\", false, nil)", ip, running, err)
	}
	if launchCalls.Load() != 0 {
		t.Fatalf("launchKCSFunc called %d times when shutting down with launch=false", launchCalls.Load())
	}

	// 4. KCS missing with launch=true -> DOES invoke launchKCSFunc and logs launching.
	buf.Reset()
	newKCSGCEClient = func() (kcsInstanceLookupClient, error) {
		return &fakeKCSGCEClient{err: &googleapi.Error{Code: http.StatusNotFound}}, nil
	}
	active, _, err := tryAccessKCS(context.Background(), log, true)
	if err != nil || !active {
		t.Fatalf("tryAccessKCS(missing, launch=true) = (%v, _, %v), want (true, nil)", active, err)
	}
	if launchCalls.Load() != 1 {
		t.Fatalf("launchKCSFunc called %d times, want 1", launchCalls.Load())
	}
	if !strings.Contains(buf.String(), "KCS is not running, launching it") {
		t.Fatalf("expected 'KCS is not running, launching it' in log, got: %s", buf.String())
	}
}
